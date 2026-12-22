// The persistent-session storage helpers (plan §1): one deterministic RWO
// PVC per (user, project), adopted only after an ownership check, compared
// and grown through spec.resources.requests.storage, never shrunk, and never
// deleted by the session lifecycle. The runner's RBAC mirrors this exactly:
// get/create/update and nothing more
// (deploy/helm/pacwai/templates/rbac-runner.yaml).
package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ErrSessionStorageSizeRequired is the fail-closed rejection of a NEW
// persistent PVC whose request omits the effective storage size (plan §1:
// "le runner n'a aucun défaut de taille fixe"). Selecting the initial size is
// an admin/domain policy decision — the domain resolves it from the persisted
// admin bounds (min_storage_size for a new claim) and must pass it in
// SessionRequest.StorageSize; the runner never invents a default. An EXISTING
// claim with an omitted size is unaffected: it reuses its retained request
// (the recovery path), see adoptSessionPVC.
var ErrSessionStorageSizeRequired = errors.New("a new persistent PVC requires an explicit storage size")

// The ownership markers checked before an existing claim is adopted (plan §1:
// "Les labels/annotations de propriété sont vérifiés avant adoption"). Both a
// label and an annotation carry the pair, so a claim stamped by something
// else — or by another pacwai pair — is refused, not attached. The ids are
// system-generated tokens that are valid Kubernetes label values; a malformed
// id fails closed at the API server instead.
const (
	sessionPVCUserLabel         = "pacwai.io/user-id"
	sessionPVCProjectLabel      = "pacwai.io/project-id"
	sessionPVCUserAnnotation    = "pacwai.io/user-id"
	sessionPVCProjectAnnotation = "pacwai.io/project-id"
)

// ErrSessionStorageShrink is the typed rejection for a requested size below
// the retained claim's spec.resources.requests.storage (plan §1: "jamais de
// shrink" — the API answers 409 with the existing size). The recovery is a
// restart with storage_size omitted to reuse the retained size; retrying the
// same smaller size can never succeed.
var ErrSessionStorageShrink = errors.New("requested storage size is below the retained PVC")

// sessionPVCNamePrefix and the digest width below make the claim name exactly
// 63 characters — a DNS-1123 label by construction (lowercase hex + dashes).
const (
	sessionPVCNamePrefix      = "pacwai-"
	sessionPVCNameDigestChars = 63 - len(sessionPVCNamePrefix)
)

// sessionPVCName derives the deterministic claim name for a (user, project)
// pair: "pacwai-" + the first 56 hex digits of SHA-256(userID NUL projectID).
// The NUL separator makes pair boundaries unforgeable, and the digest makes
// distinct pairs collision-free and identical pairs stable across restarts —
// so a re-Start re-attaches the same claim and no two pairs can ever share
// one. The pair's identity travels in the ownership labels/annotations
// (checked before adoption), not in the name.
func sessionPVCName(userID, projectID string) string {
	sum := sha256.Sum256([]byte(userID + "\x00" + projectID))
	return sessionPVCNamePrefix + hex.EncodeToString(sum[:])[:sessionPVCNameDigestChars]
}

// buildSessionPVC renders the claim a new persistent session gets: RWO, the
// requested storage as spec.resources.requests.storage, and the ownership
// markers. Nothing here is deleted by the runner — session stop/delete retain
// the claim (plan §1), and the RBAC grant carries no delete verb.
func buildSessionPVC(claimName, ns, userID, projectID, size string) (*corev1.PersistentVolumeClaim, error) {
	quantity, err := resource.ParseQuantity(size)
	if err != nil {
		return nil, fmt.Errorf("parse storage size %q: %w", size, err)
	}
	// Defense in depth — the domain owns the API-level 422: a claim is never
	// rendered with a zero or negative storage request. ParseQuantity happily
	// parses "0" and "-1Gi"; only the API server would reject them later,
	// after a pod was built around the claim.
	if quantity.Sign() <= 0 {
		return nil, fmt.Errorf("storage size %q is not a positive quantity: a persistent PVC request must be greater than zero", size)
	}
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      claimName,
			Namespace: ns,
			Labels: map[string]string{
				sessionPVCUserLabel:    userID,
				sessionPVCProjectLabel: projectID,
			},
			Annotations: map[string]string{
				sessionPVCUserAnnotation:    userID,
				sessionPVCProjectAnnotation: projectID,
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: quantity,
				},
			},
		},
	}, nil
}

// sessionPVCOwnedBy reports whether an existing claim carries BOTH the label
// and the annotation ownership pair for (userID, projectID). Missing or
// foreign metadata means the claim is not this pair's to adopt — fail closed
// (plan §1). Indexing a nil map yields "", so a claim with stripped metadata
// is rejected by the same check.
func sessionPVCOwnedBy(claim *corev1.PersistentVolumeClaim, userID, projectID string) bool {
	if claim.Labels[sessionPVCUserLabel] != userID || claim.Labels[sessionPVCProjectLabel] != projectID {
		return false
	}
	return claim.Annotations[sessionPVCUserAnnotation] == userID &&
		claim.Annotations[sessionPVCProjectAnnotation] == projectID
}

// ensureSessionPVC is the get-or-create + size protocol for a persistent
// session's claim (plan §1), run BEFORE the pod is created so a rejected size
// or a failed growth never leaves a pod behind:
//
//   - missing claim  → create it at the requested size; an omitted size is
//     refused (ErrSessionStorageSizeRequired), never defaulted — the runner
//     has no fixed size of its own;
//   - existing claim → adopt only after the ownership check, then compare the
//     requested size against spec.resources.requests.storage as
//     resource.Quantity values: omitted or equal → reuse; larger → one
//     explicit growth Update; smaller → ErrSessionStorageShrink, no Update.
//
// The claim is never deleted here or anywhere in the session lifecycle, and
// its size is read from the claim itself — there is no metadata table.
func (s *K8sSession) ensureSessionPVC(ctx context.Context, ns string, req SessionRequest) (string, error) {
	claimName := sessionPVCName(req.UserID, req.ProjectID)
	claims := s.client.CoreV1().PersistentVolumeClaims(ns)
	existing, err := claims.Get(ctx, claimName, metav1.GetOptions{})
	if err == nil {
		if err := s.adoptSessionPVC(ctx, ns, existing, req); err != nil {
			return "", err
		}
		return claimName, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("k8s session runner: get PVC %q in %q: %w", claimName, ns, err)
	}
	// Fail closed (plan §1): the runner has no fixed size default. A NEW
	// claim requires the effective size the domain resolved from its persisted
	// admin bounds and passed in — inventing one here would silently attach the
	// pair to a volume of the runner's choosing. An EXISTING claim with an
	// omitted size is unaffected (the adoption path reuses the retained size).
	if req.StorageSize == "" {
		return "", fmt.Errorf("k8s session runner: new persistent PVC %q in %q requires an explicit storage size — the domain must resolve it from the admin policy: %w",
			claimName, ns, ErrSessionStorageSizeRequired)
	}
	claim, err := buildSessionPVC(claimName, ns, req.UserID, req.ProjectID, req.StorageSize)
	if err != nil {
		return "", fmt.Errorf("k8s session runner: %w", err)
	}
	if _, err := claims.Create(ctx, claim, metav1.CreateOptions{}); err == nil {
		return claimName, nil
	} else if !apierrors.IsAlreadyExists(err) {
		return "", fmt.Errorf("k8s session runner: create PVC %q in %q: %w", claimName, ns, err)
	}
	// Lost a create race for the same pair: adopt the winner through the same
	// ownership + size protocol (get-or-create, never delete-and-recreate).
	existing, err = claims.Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("k8s session runner: get PVC %q in %q after create race: %w", claimName, ns, err)
	}
	if err := s.adoptSessionPVC(ctx, ns, existing, req); err != nil {
		return "", err
	}
	return claimName, nil
}

// adoptSessionPVC runs the adoption half of the protocol on a fetched claim:
// ownership first, then the size comparison against
// spec.resources.requests.storage (never status.capacity, which the
// provisioner may round — plan §1).
func (s *K8sSession) adoptSessionPVC(ctx context.Context, ns string, claim *corev1.PersistentVolumeClaim, req SessionRequest) error {
	if !sessionPVCOwnedBy(claim, req.UserID, req.ProjectID) {
		return fmt.Errorf("k8s session runner: PVC %q in %q is not owned by user %q / project %q — refusing to adopt a claim with missing or foreign ownership metadata",
			claim.Name, ns, req.UserID, req.ProjectID)
	}
	if req.StorageSize == "" {
		// Omitted: reuse the retained size as-is (the plan's recovery path).
		return nil
	}
	wanted, err := resource.ParseQuantity(req.StorageSize)
	if err != nil {
		return fmt.Errorf("k8s session runner: parse requested storage size %q: %w", req.StorageSize, err)
	}
	// The same defense in depth on the adoption half: a non-positive request
	// can never be adopted, compared or grown to. Omitted (""), equal, larger
	// and smaller requests keep the documented behavior above.
	if wanted.Sign() <= 0 {
		return fmt.Errorf("k8s session runner: requested storage size %q is not a positive quantity — refusing to adopt or grow a claim to a non-positive request", req.StorageSize)
	}
	current, ok := claim.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok || current.IsZero() {
		return fmt.Errorf("k8s session runner: retained PVC %q in %q has no spec.resources.requests.storage; cannot compare sizes — refusing to guess", claim.Name, ns)
	}
	switch cmp := wanted.Cmp(current); {
	case cmp < 0:
		return fmt.Errorf("k8s session runner: requested storage size %s is smaller than the retained PVC %q request %s — shrinking is never performed; restart with storage_size omitted to reuse the retained size: %w",
			wanted.String(), claim.Name, current.String(), ErrSessionStorageShrink)
	case cmp == 0:
		// Equal as quantities (not as strings): reuse, no Update.
		return nil
	default:
		// Larger: one explicit growth Update of spec.resources.requests.storage
		// (plan §1). A failed update (a StorageClass without
		// allowVolumeExpansion, quota, …) fails the start WITHOUT creating a
		// pod and WITHOUT a partially modified claim.
		grown := claim.DeepCopy()
		grown.Spec.Resources.Requests[corev1.ResourceStorage] = wanted
		if _, err := s.client.CoreV1().PersistentVolumeClaims(ns).Update(ctx, grown, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("k8s session runner: grow PVC %q in %q to %s: %w", claim.Name, ns, wanted.String(), err)
		}
		return nil
	}
}
