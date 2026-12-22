package runner

// Planned PVC + multi-repo contract tests for the session runner.
//
// These tests use client-go's fake clientset (the house pattern in this
// package) and never contact a cluster. They pin only the observable contract
// from /tmp/opencode/pacwai-session-pvc-clone-plan.md:
//
//   - persistent_storage selects a deterministic per-(user,project) PVC while
//     the historical emptyDir path remains unchanged;
//   - an existing claim is adopted only after ownership checks, compared and
//     grown through spec.resources.requests.storage, and never shrunk;
//   - session stop retains the PVC and the runner has no PVC-delete behavior
//     (or RBAC verb);
//   - pod termination and clone readiness are bounded;
//   - every linked repo is injected as a tokenless PACWAI_WORKSPACE_REPOS
//     manifest;
//   - MockSession preserves persistent workspace state across stop/start while
//     ephemeral sessions still reset.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	pvcCloneTestUser    = "usr_1234567890ab"
	pvcCloneTestProject = "prj_1234567890ab"
	pvcCloneTestNS      = "pacwai-acme"
	// pvcCloneTestStorageSize represents an effective size selected by the
	// domain from its admin-configured bounds. The runner must receive it; it
	// must not invent a fixed global default of its own.
	pvcCloneTestStorageSize = "20Gi"
)

func persistentSessionReq(sessionID string) SessionRequest {
	return SessionRequest{
		SessionID:         sessionID,
		WorkspaceSlug:     "acme",
		UserID:            pvcCloneTestUser,
		ProjectID:         pvcCloneTestProject,
		PersistentStorage: true,
		StorageSize:       pvcCloneTestStorageSize,
		GitToken:          "personal-pat-not-for-manifest",
		ProviderToken:     "provider-key-not-for-manifest",
	}
}

func listSessionPVCs(t *testing.T, ctx context.Context, client *fake.Clientset, ns string) []corev1.PersistentVolumeClaim {
	t.Helper()
	list, err := client.CoreV1().PersistentVolumeClaims(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list PVCs in %q: %v", ns, err)
	}
	return list.Items
}

func pvcStorageRequest(t *testing.T, pvc *corev1.PersistentVolumeClaim) resource.Quantity {
	t.Helper()
	q, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok || q.IsZero() {
		t.Fatalf("PVC %q has no spec.resources.requests.storage: %+v", pvc.Name, pvc.Spec.Resources)
	}
	return q
}

func pvcActions(client *fake.Clientset, verb string) []k8stesting.Action {
	var out []k8stesting.Action
	for _, action := range client.Actions() {
		if action.GetVerb() == verb && action.GetResource().Resource == "persistentvolumeclaims" {
			out = append(out, action)
		}
	}
	return out
}

func actionIndex(actions []k8stesting.Action, predicate func(k8stesting.Action) bool) int {
	for i, action := range actions {
		if predicate(action) {
			return i
		}
	}
	return -1
}

func isPVCAction(verb string) func(k8stesting.Action) bool {
	return func(action k8stesting.Action) bool {
		return action.GetVerb() == verb && action.GetResource().Resource == "persistentvolumeclaims"
	}
}

func isPodAction(verb string) func(k8stesting.Action) bool {
	return func(action k8stesting.Action) bool {
		return action.GetVerb() == verb && action.GetResource().Resource == "pods" && action.GetSubresource() == ""
	}
}

// TestK8sSessionPersistentStorageCoversEmptyDir pins the central storage
// switch: false keeps the historical emptyDir and creates no PVC; true replaces
// that volume with a ReadWriteOnce PVC using the explicit effective size the
// domain supplied. An omitted new-PVC size is fail-closed because selecting the
// initial size is an admin/domain policy decision, not a runner default.
func TestK8sSessionPersistentStorageCoversEmptyDir(t *testing.T) {
	ctx := context.Background()

	t.Run("empty remains emptyDir", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		req := persistentSessionReq("ses_empty_1")
		req.PersistentStorage = false
		req.StorageSize = ""
		if _, _, err := NewK8sSession(client, sessionTestCfg()).StartSession(ctx, req); err != nil {
			t.Fatalf("StartSession = %v, want nil", err)
		}
		if got := listSessionPVCs(t, ctx, client, pvcCloneTestNS); len(got) != 0 {
			t.Fatalf("PVCs = %d, want 0 for an ephemeral session", len(got))
		}
		pod, err := client.CoreV1().Pods(pvcCloneTestNS).Get(ctx, "ses-empty-1", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get pod: %v", err)
		}
		vol := sessionVolume(t, pod, workspaceVolume)
		if vol.PersistentVolumeClaim != nil || vol.EmptyDir == nil {
			t.Errorf("persistent_storage=false must keep the historical emptyDir, got %+v", vol.VolumeSource)
		}
	})

	t.Run("explicit effective size creates RWO PVC and mounts it", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		req := persistentSessionReq("ses_pvc_1")
		if _, _, err := NewK8sSession(client, sessionTestCfg()).StartSession(ctx, req); err != nil {
			t.Fatalf("StartSession = %v, want nil", err)
		}
		claims := listSessionPVCs(t, ctx, client, pvcCloneTestNS)
		if len(claims) != 1 {
			t.Fatalf("PVCs = %d, want exactly 1 (%v)", len(claims), pvcNames(claims))
		}
		claim := claims[0]
		if !slices.Contains(claim.Spec.AccessModes, corev1.ReadWriteOnce) {
			t.Errorf("PVC access modes = %v, want ReadWriteOnce", claim.Spec.AccessModes)
		}
		if got := pvcStorageRequest(t, &claim); got.Cmp(resource.MustParse(req.StorageSize)) != 0 {
			t.Errorf("new PVC request = %s, want domain-supplied effective size %s", got.String(), req.StorageSize)
		}
		if !dns1123LabelRE.MatchString(claim.Name) || len(claim.Name) > 63 {
			t.Errorf("PVC name %q is not a deterministic DNS-1123 label", claim.Name)
		}

		pod, err := client.CoreV1().Pods(pvcCloneTestNS).Get(ctx, "ses-pvc-1", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get pod: %v", err)
		}
		vol := sessionVolume(t, pod, workspaceVolume)
		if vol.EmptyDir != nil {
			t.Errorf("persistent session must not also receive an emptyDir: %+v", vol.VolumeSource)
		}
		if vol.PersistentVolumeClaim == nil || vol.PersistentVolumeClaim.ClaimName != claim.Name {
			t.Fatalf("pod PVC mount = %+v, want claim %q", vol.PersistentVolumeClaim, claim.Name)
		}
		if p, ok := mountPath(pod.Spec.Containers[0], workspaceVolume); !ok || p != workspaceMount {
			t.Errorf("workspace volume mount = (%q,%v), want (%q,true)", p, ok, workspaceMount)
		}
	})

	t.Run("new PVC without effective size fails closed", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		req := persistentSessionReq("ses_pvc_no_size")
		req.StorageSize = ""
		if _, _, err := NewK8sSession(client, sessionTestCfg()).StartSession(ctx, req); err == nil {
			t.Fatal("StartSession creating a new PVC without an effective size = nil, want a fail-closed error")
		}
		if got := listSessionPVCs(t, ctx, client, pvcCloneTestNS); len(got) != 0 {
			t.Errorf("PVCs = %d (%v), want 0 after a missing effective size", len(got), pvcNames(got))
		}
		if _, err := client.CoreV1().Pods(pvcCloneTestNS).Get(ctx, sessionPodName(req.SessionID), metav1.GetOptions{}); err == nil {
			t.Error("pod was created despite the missing effective storage size")
		}
	})
}

func sessionVolume(t *testing.T, pod *corev1.Pod, name string) corev1.Volume {
	t.Helper()
	for _, vol := range pod.Spec.Volumes {
		if vol.Name == name {
			return vol
		}
	}
	t.Fatalf("volume %q missing from pod %q", name, pod.Name)
	return corev1.Volume{}
}

func pvcNames(claims []corev1.PersistentVolumeClaim) []string {
	out := make([]string, 0, len(claims))
	for _, claim := range claims {
		out = append(out, claim.Name)
	}
	return out
}

// TestK8sSessionPVCNameIsPerUserProject pins deterministic reuse: two session
// rows for one pair share one claim, while either identity component produces a
// different claim. The concrete name is deliberately not pinned; only its
// determinism, DNS safety and cardinality are contractual.
func TestK8sSessionPVCNameIsPerUserProject(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	s := NewK8sSession(client, sessionTestCfg())

	reqA := persistentSessionReq("ses_owner_a")
	if _, _, err := s.StartSession(ctx, reqA); err != nil {
		t.Fatalf("StartSession A = %v", err)
	}
	first := listSessionPVCs(t, ctx, client, pvcCloneTestNS)
	if len(first) != 1 {
		t.Fatalf("after A: PVCs = %v, want one", pvcNames(first))
	}

	reqB := persistentSessionReq("ses_owner_b")
	if _, _, err := s.StartSession(ctx, reqB); err != nil {
		t.Fatalf("StartSession B = %v", err)
	}
	second := listSessionPVCs(t, ctx, client, pvcCloneTestNS)
	if len(second) != 1 || second[0].Name != first[0].Name {
		t.Fatalf("same (user,project) claims = %v, want one stable %q", pvcNames(second), first[0].Name)
	}

	reqC := persistentSessionReq("ses_other_user")
	reqC.UserID = "usr_other00000000"
	if _, _, err := s.StartSession(ctx, reqC); err != nil {
		t.Fatalf("StartSession other user = %v", err)
	}
	reqD := persistentSessionReq("ses_other_project")
	reqD.ProjectID = "prj_other0000000"
	if _, _, err := s.StartSession(ctx, reqD); err != nil {
		t.Fatalf("StartSession other project = %v", err)
	}
	all := listSessionPVCs(t, ctx, client, pvcCloneTestNS)
	if len(all) != 3 {
		t.Fatalf("after distinct identities: PVCs = %d (%v), want 3", len(all), pvcNames(all))
	}
	if n := countString(pvcNames(all), first[0].Name); n != 1 {
		t.Errorf("base claim name appears %d times, want once", n)
	}
}

// TestK8sSessionPVCOwnershipIsCheckedBeforeAdoption pins fail-closed adoption.
// A claim with the right deterministic name but missing or foreign ownership
// metadata must not be attached to another user/project pair.
func TestK8sSessionPVCOwnershipIsCheckedBeforeAdoption(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		mutate func(*corev1.PersistentVolumeClaim, SessionRequest)
	}{
		{"missing ownership metadata", func(claim *corev1.PersistentVolumeClaim, _ SessionRequest) {
			claim.Labels = nil
			claim.Annotations = nil
		}},
		{"foreign ownership metadata", func(claim *corev1.PersistentVolumeClaim, req SessionRequest) {
			replaceIdentityValues(&claim.Labels, req.UserID, req.ProjectID, "usr_intruder00000", "prj_intruder000")
			replaceIdentityValues(&claim.Annotations, req.UserID, req.ProjectID, "usr_intruder00000", "prj_intruder000")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			s := NewK8sSession(client, sessionTestCfg())
			req := persistentSessionReq("ses_ownership_ok")
			if _, _, err := s.StartSession(ctx, req); err != nil {
				t.Fatalf("seeding StartSession = %v", err)
			}
			original := listSessionPVCs(t, ctx, client, pvcCloneTestNS)[0]

			// Force the next Get to return a same-named claim with bad
			// ownership without needing to know the implementation's label
			// or annotation keys.
			foreign := original.DeepCopy()
			tc.mutate(foreign, req)
			client.PrependReactor("get", "persistentvolumeclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
				get, ok := action.(k8stesting.GetAction)
				if !ok || get.GetName() != original.Name {
					return false, nil, nil
				}
				return true, foreign.DeepCopyObject(), nil
			})

			next := persistentSessionReq("ses_ownership_next")
			if _, _, err := s.StartSession(ctx, next); err == nil {
				t.Fatal("StartSession adopting an unowned/foreign PVC = nil, want an error")
			}
			if _, err := client.CoreV1().Pods(pvcCloneTestNS).Get(ctx, sessionPodName(next.SessionID), metav1.GetOptions{}); err == nil {
				t.Error("a pod was created despite the PVC ownership failure")
			}
		})
	}
}

func replaceIdentityValues(target *map[string]string, userID, projectID, replacementUser, replacementProject string) {
	if *target == nil {
		return
	}
	for key, value := range *target {
		switch value {
		case userID:
			(*target)[key] = replacementUser
		case projectID:
			(*target)[key] = replacementProject
		}
	}
}

// TestK8sSessionPVCUsesSpecRequestForEqualityAndGrowth pins the existing-PVC
// size protocol: compare resource.Quantity values (not strings), omit means
// reuse the retained spec request, equal means no update, larger means one
// explicit Update of spec.resources.requests, and smaller is a hard error with
// no Update and no new pod.
func TestK8sSessionPVCUsesSpecRequestForEqualityAndGrowth(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	s := NewK8sSession(client, sessionTestCfg())

	base := persistentSessionReq("ses_size_base")
	base.StorageSize = "20Gi"
	if _, _, err := s.StartSession(ctx, base); err != nil {
		t.Fatalf("seed StartSession = %v", err)
	}
	claims := listSessionPVCs(t, ctx, client, pvcCloneTestNS)
	if len(claims) != 1 {
		t.Fatalf("seed PVCs = %d, want 1", len(claims))
	}
	claimName := claims[0].Name

	t.Run("omitted size reuses the retained request", func(t *testing.T) {
		before := len(client.Actions())
		req := persistentSessionReq("ses_size_omitted")
		req.StorageSize = ""
		if _, _, err := s.StartSession(ctx, req); err != nil {
			t.Fatalf("omitted-size StartSession = %v, want retained PVC reuse", err)
		}
		updates := pvcActionsForActions(client.Actions()[before:], "update")
		if len(updates) != 0 {
			t.Errorf("omitted size performed %d PVC updates, want 0", len(updates))
		}
		claim, err := client.CoreV1().PersistentVolumeClaims(pvcCloneTestNS).Get(ctx, claimName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get claim: %v", err)
		}
		if got := pvcStorageRequest(t, claim); got.Cmp(resource.MustParse("20Gi")) != 0 {
			t.Errorf("claim request after omitted-size start = %s, want unchanged 20Gi", got.String())
		}
		if _, err := client.CoreV1().Pods(pvcCloneTestNS).Get(ctx, sessionPodName(req.SessionID), metav1.GetOptions{}); err != nil {
			t.Errorf("omitted-size restart did not create its pod: %v", err)
		}
	})

	t.Run("equivalent quantity does not update", func(t *testing.T) {
		req := persistentSessionReq("ses_size_equal")
		req.StorageSize = "20480Mi" // exactly 20Gi, but a different string
		if _, _, err := s.StartSession(ctx, req); err != nil {
			t.Fatalf("equal-size StartSession = %v", err)
		}
		if updates := pvcActions(client, "update"); len(updates) != 0 {
			t.Errorf("equivalent size performed %d PVC updates, want 0", len(updates))
		}
		claim, err := client.CoreV1().PersistentVolumeClaims(pvcCloneTestNS).Get(ctx, claimName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get claim: %v", err)
		}
		if got := pvcStorageRequest(t, claim); got.Cmp(resource.MustParse("20Gi")) != 0 {
			t.Errorf("claim request after equal-size start = %s, want 20Gi", got.String())
		}
	})

	t.Run("larger size performs one explicit update before pod create", func(t *testing.T) {
		before := len(client.Actions())
		req := persistentSessionReq("ses_size_grow")
		req.StorageSize = "30Gi"
		if _, _, err := s.StartSession(ctx, req); err != nil {
			t.Fatalf("grow StartSession = %v", err)
		}
		actions := client.Actions()[before:]
		updateAt := actionIndex(actions, isPVCAction("update"))
		podCreateAt := actionIndex(actions, isPodAction("create"))
		if updateAt < 0 {
			t.Fatal("larger size did not Update the existing PVC")
		}
		if podCreateAt < 0 || podCreateAt < updateAt {
			t.Errorf("pod create index = %d, PVC update index = %d; pod must be created after explicit growth", podCreateAt, updateAt)
		}
		claim, err := client.CoreV1().PersistentVolumeClaims(pvcCloneTestNS).Get(ctx, claimName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get claim: %v", err)
		}
		if got := pvcStorageRequest(t, claim); got.Cmp(resource.MustParse("30Gi")) != 0 {
			t.Errorf("grown claim request = %s, want 30Gi", got.String())
		}
	})

	t.Run("smaller size fails without update or pod", func(t *testing.T) {
		before := len(client.Actions())
		req := persistentSessionReq("ses_size_shrink")
		req.StorageSize = "10Gi"
		if _, _, err := s.StartSession(ctx, req); err == nil {
			t.Fatal("smaller-size StartSession = nil, want a shrink error")
		}
		actions := client.Actions()[before:]
		if updates := pvcActionsForActions(actions, "update"); len(updates) != 0 {
			t.Errorf("shrink performed %d PVC updates, want 0", len(updates))
		}
		if creates := pvcActionsForActions(actions, "create"); len(creates) != 0 {
			t.Errorf("shrink created %d PVCs, want 0", len(creates))
		}
		if pods, err := client.CoreV1().Pods(pvcCloneTestNS).List(ctx, metav1.ListOptions{}); err == nil {
			for _, pod := range pods.Items {
				if pod.Name == sessionPodName(req.SessionID) {
					t.Error("shrink created a pod despite the rejected size")
				}
			}
		}
		claim, err := client.CoreV1().PersistentVolumeClaims(pvcCloneTestNS).Get(ctx, claimName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get claim after rejected shrink: %v", err)
		}
		if got := pvcStorageRequest(t, claim); got.Cmp(resource.MustParse("30Gi")) != 0 {
			t.Errorf("claim request after rejected shrink = %s, want unchanged 30Gi", got.String())
		}
	})
}

func pvcActionsForActions(actions []k8stesting.Action, verb string) []k8stesting.Action {
	var out []k8stesting.Action
	for _, action := range actions {
		if action.GetVerb() == verb && action.GetResource().Resource == "persistentvolumeclaims" {
			out = append(out, action)
		}
	}
	return out
}

// TestK8sSessionPVCUpdateFailureDoesNotCreatePod pins the plan's fail-closed
// expansion path: an Update error must prevent pod creation and leave the
// stored claim unchanged.
func TestK8sSessionPVCUpdateFailureDoesNotCreatePod(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	s := NewK8sSession(client, sessionTestCfg())
	base := persistentSessionReq("ses_update_base")
	base.StorageSize = "20Gi"
	if _, _, err := s.StartSession(ctx, base); err != nil {
		t.Fatalf("seed StartSession = %v", err)
	}
	claimName := listSessionPVCs(t, ctx, client, pvcCloneTestNS)[0].Name

	updateErr := errors.New("fake PVC update rejected")
	client.PrependReactor("update", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, updateErr
	})
	req := persistentSessionReq("ses_update_fail")
	req.StorageSize = "30Gi"
	if _, _, err := s.StartSession(ctx, req); err == nil {
		t.Fatal("StartSession with failed PVC growth = nil, want error")
	}
	if _, err := client.CoreV1().Pods(pvcCloneTestNS).Get(ctx, sessionPodName(req.SessionID), metav1.GetOptions{}); err == nil {
		t.Error("pod was created despite PVC update failure")
	}
	claim, err := client.CoreV1().PersistentVolumeClaims(pvcCloneTestNS).Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get claim: %v", err)
	}
	if got := pvcStorageRequest(t, claim); got.Cmp(resource.MustParse("20Gi")) != 0 {
		t.Errorf("claim changed after failed update = %s, want 20Gi", got.String())
	}
}

// TestK8sSessionPVCStopRetainsClaimAndNeverDeletes pins lifecycle retention.
// Stop (the runner's delete-session primitive) removes only the pod and issues
// no persistentvolumeclaims delete action.
func TestK8sSessionPVCStopRetainsClaimAndNeverDeletes(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	s := NewK8sSession(client, sessionTestCfg())
	req := persistentSessionReq("ses_retain")
	ns, pod, err := s.StartSession(ctx, req)
	if err != nil {
		t.Fatalf("StartSession = %v", err)
	}
	claimName := listSessionPVCs(t, ctx, client, pvcCloneTestNS)[0].Name
	if err := s.StopSession(ctx, ns, pod); err != nil {
		t.Fatalf("StopSession = %v", err)
	}
	if _, err := client.CoreV1().Pods(ns).Get(ctx, pod, metav1.GetOptions{}); err == nil {
		t.Error("pod still exists after StopSession")
	}
	if _, err := client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, claimName, metav1.GetOptions{}); err != nil {
		t.Errorf("PVC did not survive StopSession: %v", err)
	}
	if deletes := pvcActions(client, "delete"); len(deletes) != 0 {
		t.Errorf("session lifecycle issued %d PVC deletes, want 0", len(deletes))
	}
}

// TestK8sSessionWaitsForOldPodTermination pins the bounded delete-then-create
// and stop waits. The fake delete reactor deliberately leaves the old pod in
// place; a short caller context must produce a retryable failure rather than
// attaching the RWO PVC or creating a replacement pod.
func TestK8sSessionWaitsForOldPodTermination(t *testing.T) {
	ctx := context.Background()

	t.Run("start does not reattach while old pod exists", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		s := NewK8sSession(client, sessionTestCfg())
		req := persistentSessionReq("ses_wait_start")
		if _, _, err := s.StartSession(ctx, req); err != nil {
			t.Fatalf("seed StartSession = %v", err)
		}
		oldPod := sessionPodName(req.SessionID)
		before := len(client.Actions())
		client.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, nil // no-op: the old pod remains Terminating
		})

		waitCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if _, _, err := s.StartSession(waitCtx, req); err == nil {
			t.Fatal("StartSession with a lingering old pod = nil, want a bounded retryable error")
		}
		actions := client.Actions()[before:]
		if creates := pvcActionsForActions(actions, "create"); len(creates) != 0 {
			t.Errorf("lingering old pod allowed %d new PVC creates, want 0", len(creates))
		}
		if _, err := client.CoreV1().Pods(pvcCloneTestNS).Get(ctx, oldPod, metav1.GetOptions{}); err != nil {
			t.Errorf("old pod disappeared despite the no-op delete reactor: %v", err)
		}
	})

	t.Run("stop returns error while pod remains", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		s := NewK8sSession(client, sessionTestCfg())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ses-wait-stop", Namespace: pvcCloneTestNS}}
		if _, err := client.CoreV1().Pods(pvcCloneTestNS).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed pod: %v", err)
		}
		client.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, nil
		})
		waitCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if err := s.StopSession(waitCtx, pvcCloneTestNS, pod.Name); err == nil {
			t.Fatal("StopSession with a lingering pod = nil, want a bounded retryable error")
		}
		if _, err := client.CoreV1().Pods(pvcCloneTestNS).Get(ctx, pod.Name, metav1.GetOptions{}); err != nil {
			t.Errorf("StopSession removed a pod the fake server refused to delete: %v", err)
		}
	})
}

// TestK8sSessionClonePathWaitsForReadiness pins the new clone startup gate.
// A pending pod is not success; a failed session container is a typed startup
// failure and must not be left presented as a running session. A Ready pod is
// still accepted.
func TestK8sSessionClonePathWaitsForReadiness(t *testing.T) {
	ctx := context.Background()
	repos := []SessionRepo{testSessionRepo(0)}

	t.Run("pending pod is not success", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		s := NewK8sSession(client, sessionTestCfg())
		req := persistentSessionReq("ses_clone_pending")
		req.Repos = repos
		req.AllowedHosts = []string{"github.com"}
		waitCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if _, _, err := s.StartSession(waitCtx, req); err == nil {
			t.Fatal("StartSession returned success for a pod that never became Ready")
		}
	})

	t.Run("failed container returns error and cleans pod", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			created, ok := action.(k8stesting.CreateAction)
			if !ok {
				return false, nil, nil
			}
			pod, ok := created.GetObject().(*corev1.Pod)
			if !ok {
				return false, nil, nil
			}
			pod.Status.Phase = corev1.PodFailed
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name: sessionContainerName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason:  "ContainerCannotRun",
					Message: "clone failed",
				}},
			}}
			return false, nil, nil
		})
		s := NewK8sSession(client, sessionTestCfg())
		req := persistentSessionReq("ses_clone_failed")
		req.Repos = repos
		req.AllowedHosts = []string{"github.com"}
		if _, _, err := s.StartSession(ctx, req); err == nil {
			t.Fatal("StartSession with a failed clone container = nil, want error")
		}
		if _, err := client.CoreV1().Pods(pvcCloneTestNS).Get(ctx, sessionPodName(req.SessionID), metav1.GetOptions{}); err == nil {
			t.Error("failed clone pod was left behind instead of stopped and awaited")
		}
	})

	t.Run("ready pod succeeds", func(t *testing.T) {
		ln, port := listenOnLoopback(t)
		client := fake.NewSimpleClientset()
		client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			created, ok := action.(k8stesting.CreateAction)
			if !ok {
				return false, nil, nil
			}
			pod, ok := created.GetObject().(*corev1.Pod)
			if !ok {
				return false, nil, nil
			}
			pod.Status.Phase = corev1.PodRunning
			pod.Status.PodIP = "127.0.0.1"
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: sessionContainerName, Ready: true}}
			return false, nil, nil
		})
		cfg := sessionTestCfg()
		cfg.SessionPort = port
		s := NewK8sSession(client, cfg)
		req := persistentSessionReq("ses_clone_ready")
		req.Repos = repos
		req.AllowedHosts = []string{"github.com"}
		if _, _, err := s.StartSession(ctx, req); err != nil {
			t.Fatalf("StartSession with Ready clone pod = %v, want nil", err)
		}
		_ = ln
	})
}

func testSessionRepo(i int) SessionRepo {
	return SessionRepo{
		ID:       "repo_" + strconv.Itoa(i),
		Provider: "github",
		BaseURL:  "https://github.com",
		Owner:    "acme",
		Name:     "api",
		Path:     "github/acme/api",
	}
}

// TestBuildSessionPodInjectsTokenlessMultiRepoManifest pins PACWAI_WORKSPACE_REPOS
// as the complete, ordered tokenless manifest. BaseURL is the repository host
// base (not a full clone URL), while Path is the provider-rooted workspace
// path; nested GitLab owners remain one normalized owner segment. The pod may
// still carry the personal PAT through its existing credential channel; the
// manifest itself must not contain it or any repository token field.
func TestBuildSessionPodInjectsTokenlessMultiRepoManifest(t *testing.T) {
	repos := []SessionRepo{
		{ID: "repo_api", Provider: "github", BaseURL: "https://github.com", Owner: "acme", Name: "api", Path: "github/acme/api"},
		{ID: "repo_svc", Provider: "gitlab", BaseURL: "https://gitlab.example.com", Owner: "group/subgroup", Name: "service", Path: "gitlab/group/subgroup/service"},
	}
	req := persistentSessionReq("ses_manifest")
	req.Repos = repos
	req.GitToken = "personal-pat-sentinel"
	req.ProviderToken = "provider-key-sentinel"

	pod := buildSessionPod(req, pvcCloneTestNS, sessionPodName(req.SessionID), sessionTestCfg())
	raw, ok := envValue(pod.Spec.Containers[0], "PACWAI_WORKSPACE_REPOS")
	if !ok {
		t.Fatal("env PACWAI_WORKSPACE_REPOS is missing")
	}
	if strings.Contains(raw, req.GitToken) || strings.Contains(raw, req.ProviderToken) {
		t.Fatalf("manifest contains a pod credential sentinel: %s", raw)
	}
	var got []SessionRepo
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal manifest %q: %v", raw, err)
	}
	if !reflect.DeepEqual(got, repos) {
		t.Errorf("manifest = %+v, want %+v", got, repos)
	}

	repoType := reflect.TypeOf(SessionRepo{})
	for i := 0; i < repoType.NumField(); i++ {
		name := strings.ToLower(repoType.Field(i).Name)
		if name == "token" || name == "pat" || name == "secret" || name == "password" || name == "credential" {
			t.Errorf("SessionRepo must not carry a credential field, found %s", repoType.Field(i).Name)
		}
	}
}

// TestMockSessionPersistentWorkspaceSurvivesStop pins the mock's observable
// lifecycle contract: persistent storage survives pod replacement for the same
// (user,project), while ephemeral storage still resets. It does not simulate a
// real git clone; it only proves retention wiring the domain can exercise.
func TestMockSessionPersistentWorkspaceSurvivesStop(t *testing.T) {
	ctx := context.Background()
	m := NewMockSession()

	persistent := persistentSessionReq("ses_mock_persistent")
	ns1, pod1, err := m.StartSession(ctx, persistent)
	if err != nil {
		t.Fatalf("first StartSession = %v", err)
	}
	if _, err := m.WriteSessionFile(ctx, ns1, pod1, "notes/keep.txt", "retained\n"); err != nil {
		t.Fatalf("write retained file: %v", err)
	}
	if err := m.StopSession(ctx, ns1, pod1); err != nil {
		t.Fatalf("StopSession = %v", err)
	}
	_, pod2, err := m.StartSession(ctx, persistentSessionReq("ses_mock_persistent_2"))
	if err != nil {
		t.Fatalf("second StartSession = %v", err)
	}
	file, err := m.ReadSessionFile(ctx, "pacwai-mock", pod2, "notes/keep.txt")
	if err != nil {
		t.Fatalf("persistent workspace did not survive stop/start: %v", err)
	}
	if file.Content != "retained\n" {
		t.Errorf("retained file = %q, want %q", file.Content, "retained\n")
	}

	ephemeral := persistentSessionReq("ses_mock_ephemeral")
	ephemeral.PersistentStorage = false
	_, pod3, err := m.StartSession(ctx, ephemeral)
	if err != nil {
		t.Fatalf("ephemeral StartSession = %v", err)
	}
	if _, err := m.WriteSessionFile(ctx, "pacwai-mock", pod3, "notes/keep.txt", "ephemeral\n"); err != nil {
		t.Fatalf("write ephemeral file: %v", err)
	}
	if err := m.StopSession(ctx, "pacwai-mock", pod3); err != nil {
		t.Fatalf("ephemeral StopSession = %v", err)
	}
	_, pod4, err := m.StartSession(ctx, ephemeral)
	if err != nil {
		t.Fatalf("ephemeral restart = %v", err)
	}
	if _, err := m.ReadSessionFile(ctx, "pacwai-mock", pod4, "notes/keep.txt"); err == nil {
		t.Error("ephemeral workspace survived a restart, want the historical reset")
	}
}

// TestRunnerRBACGrantsOnlyPVCGetCreateUpdate is a static deployment-contract
// guard: the runner may adopt/create/grow a PVC, but the chart must never grant
// delete. It reads the existing Helm template without rendering or contacting a
// cluster.
func TestRunnerRBACGrantsOnlyPVCGetCreateUpdate(t *testing.T) {
	data, err := os.ReadFile("../../deploy/helm/pacwai/templates/rbac-runner.yaml")
	if err != nil {
		t.Fatalf("read runner RBAC template: %v", err)
	}
	ruleRE := regexp.MustCompile(`(?s)resources:\s*\[([^\]]*)\]\s*\n\s*verbs:\s*\[([^\]]*)\]`)
	matches := ruleRE.FindAllStringSubmatch(string(data), -1)
	var found []string
	for _, match := range matches {
		resources := quotedList(match[1])
		if slices.Contains(resources, "persistentvolumeclaims") {
			found = quotedList(match[2])
		}
	}
	if len(found) == 0 {
		t.Fatal("runner RBAC has no persistentvolumeclaims rule; get/create/update are required")
	}
	got := make(map[string]bool, len(found))
	for _, verb := range found {
		got[verb] = true
	}
	for _, verb := range []string{"get", "create", "update"} {
		if !got[verb] {
			t.Errorf("PVC RBAC is missing required verb %q (has %v)", verb, found)
		}
	}
	if got["delete"] {
		t.Error("PVC RBAC grants delete; session PVCs must be retained")
	}
	if len(found) != len(got) {
		t.Errorf("PVC RBAC verbs contain duplicates: %v", found)
	}
}

func quotedList(raw string) []string {
	var out []string
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if value, err := strconv.Unquote(item); err == nil {
			out = append(out, value)
		} else {
			out = append(out, strings.Trim(item, `"'`))
		}
	}
	return out
}

func TestBuildSessionPVCRejectsNonPositiveStorage(t *testing.T) {
	for _, size := range []string{"0", "0Gi", "-1Gi", "-1024"} {
		t.Run(size, func(t *testing.T) {
			if _, err := buildSessionPVC("pacwai-test", pvcCloneTestNS, pvcCloneTestUser, pvcCloneTestProject, size); err == nil {
				t.Errorf("buildSessionPVC(size=%q) = nil error, want a non-positive quantity rejection", size)
			}

			claim, err := buildSessionPVC("pacwai-test", pvcCloneTestNS, pvcCloneTestUser, pvcCloneTestProject, "20Gi")
			if err != nil {
				t.Fatalf("build a valid retained claim: %v", err)
			}
			req := persistentSessionReq("ses-non-positive-storage")
			req.StorageSize = size
			s := NewK8sSession(fake.NewSimpleClientset(), sessionTestCfg())
			if err := s.adoptSessionPVC(context.Background(), pvcCloneTestNS, claim, req); err == nil {
				t.Errorf("adoptSessionPVC(size=%q) = nil error, want a non-positive quantity rejection", size)
			}
		})
	}
}
