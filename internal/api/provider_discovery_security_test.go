package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

func TestModelDiscoveryClientRequiresExactCanonicalBase(t *testing.T) {
	client := newModelDiscoveryClient(newDiscoveryTestConfig([]string{"https://gw.example/v1"}, discoveryInternalCIDRs))
	for _, tc := range []struct {
		name   string
		allow  string
		base   string
		allows bool
	}{
		{name: "same canonical base", allow: "https://gw.example/v1/", base: "https://GW.EXAMPLE:443/v1/", allows: true},
		{name: "root provider is not a v1 allowlist entry", allow: "https://gw.example/v1", base: "https://gw.example", allows: false},
		{name: "v1 provider is not a root allowlist entry", allow: "https://gw.example", base: "https://gw.example/v1", allows: false},
		{name: "different path is not allowed", allow: "https://gw.example/api/v1", base: "https://gw.example/v1", allows: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.cfg.ModelDiscoveryAllowlist = []string{tc.allow}
			base, err := config.ModelDiscoveryBaseURL(tc.base)
			if err != nil {
				t.Fatalf("base normalization: %v", err)
			}
			target, err := config.ModelDiscoveryTargetURL(base.String())
			if err != nil {
				t.Fatalf("target normalization: %v", err)
			}
			if got := client.allowsTarget(base, target); got != tc.allows {
				t.Errorf("allowsTarget() = %t, want %t", got, tc.allows)
			}
		})
	}
}

func TestModelDiscoveryIPPolicy(t *testing.T) {
	internal := []netip.Prefix{
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
	}
	for _, tc := range []struct {
		name     string
		ip       string
		scheme   string
		internal []netip.Prefix
		want     bool
	}{
		{name: "public HTTPS", ip: "8.8.8.8", scheme: "https", want: true},
		{name: "public HTTP is refused", ip: "8.8.8.8", scheme: "http", want: false},
		{name: "private HTTPS needs opt in", ip: "10.20.0.1", scheme: "https", want: false},
		{name: "private HTTPS with opt in", ip: "10.20.0.1", scheme: "https", internal: internal, want: true},
		{name: "private HTTP with opt in", ip: "10.20.0.1", scheme: "http", internal: internal, want: true},
		{name: "loopback needs opt in", ip: "127.0.0.1", scheme: "https", want: false},
		{name: "loopback with opt in", ip: "127.0.0.1", scheme: "https", internal: internal, want: true},
		{name: "documentation range is not public", ip: "192.0.2.1", scheme: "https", want: false},
		{name: "link local is not public", ip: "169.254.1.1", scheme: "https", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := modelDiscoveryIPAllowed(netip.MustParseAddr(tc.ip), tc.scheme, tc.internal)
			if got != tc.want {
				t.Errorf("modelDiscoveryIPAllowed(%s, %s) = %t, want %t", tc.ip, tc.scheme, got, tc.want)
			}
		})
	}
}

func TestModelDiscoveryContextIgnoresQueryAndUsesLocalScope(t *testing.T) {
	workspaceID := "workspace-local"
	ownerID := "user-local"
	req := httptest.NewRequest(http.MethodPost, "/model-providers/mp/models/discover?workspace=other&project_id=other", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyActorUser, &org.User{ID: ownerID}))
	h := &Handler{}
	for _, tc := range []struct {
		name      string
		provider  *models.ModelProvider
		workspace string
		project   string
	}{
		{name: "instance uses user only", provider: &models.ModelProvider{}},
		{name: "personal uses user only", provider: &models.ModelProvider{OwnerUserID: &ownerID}},
		{name: "workspace uses its own workspace", provider: &models.ModelProvider{WorkspaceID: &workspaceID}, workspace: workspaceID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := h.modelDiscoveryContextForProvider(req, tc.provider)
			if err != nil {
				t.Fatalf("modelDiscoveryContextForProvider: %v", err)
			}
			if got.UserID != ownerID || got.WorkspaceID != tc.workspace || got.ProjectID != tc.project {
				t.Errorf("context = %+v, want user=%s workspace=%q project=%q", got, ownerID, tc.workspace, tc.project)
			}
		})
	}
}

func TestDecodeModelDiscoveryResponseEmptyAndSingleDocument(t *testing.T) {
	result, err := decodeModelDiscoveryResponse([]byte(`{"data":[]}`))
	if err != nil {
		t.Fatalf("empty data array: %v", err)
	}
	if result.Models == nil || len(result.Models) != 0 || result.Skipped != 0 || result.Truncated {
		t.Errorf("empty result = %+v, want a non-nil empty models array", result)
	}
	if _, err := decodeModelDiscoveryResponse([]byte(`{"data":[]} {"data":[]}`)); err == nil {
		t.Fatal("multiple JSON documents were accepted")
	}
}

func TestModelDiscoveryClientPinsResolvedIPAndPreservesHost(t *testing.T) {
	hostSeen := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case hostSeen <- r.Host:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(discoveryJSONBody("gpt-5")))
	}))
	defer srv.Close()

	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("split test server address: %v", err)
	}
	providerBase := "http://fake.example:" + port
	client := newModelDiscoveryClient(newDiscoveryTestConfig([]string{providerBase}, discoveryInternalCIDRs))
	client.lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host != "fake.example" {
			return nil, errors.New("unexpected lookup host: " + host)
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}

	result, err := client.Discover(context.Background(),
		newDiscoveryTestProvider(models.ProviderTypeOpenAICompatible, providerBase), discoveryTestSecret)
	if err != nil {
		t.Fatalf("Discover() with pinned DNS = %v, want nil", err)
	}
	if len(result.Models) != 1 || result.Models[0] != "gpt-5" {
		t.Fatalf("models = %#v, want [gpt-5]", result.Models)
	}
	select {
	case got := <-hostSeen:
		want := "fake.example:" + port
		if got != want {
			t.Errorf("upstream Host = %q, want %q (hostname must survive the numeric dial)", got, want)
		}
	default:
		t.Fatal("upstream did not receive a request")
	}
}

func TestWriteModelDiscoveryErrorIsTypedAndDoesNotEchoCause(t *testing.T) {
	const secret = "sk-fake-discovery-key-000000"
	for _, tc := range []struct {
		code   string
		status int
	}{
		{code: modelDiscoveryCodeDisabled, status: http.StatusServiceUnavailable},
		{code: modelDiscoveryCodeUnavailable, status: http.StatusServiceUnavailable},
		{code: modelDiscoveryCodeNotAllowlisted, status: http.StatusForbidden},
		{code: modelDiscoveryCodeInvalidEndpoint, status: http.StatusUnprocessableEntity},
		{code: modelDiscoveryCodeUpstreamStatus, status: http.StatusBadGateway},
		{code: modelDiscoveryCodeInvalidResponse, status: http.StatusBadGateway},
		{code: modelDiscoveryCodeTooLarge, status: http.StatusBadGateway},
		{code: modelDiscoveryCodeTimeout, status: http.StatusGatewayTimeout},
	} {
		t.Run(tc.code, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writeModelDiscoveryError(recorder, newModelDiscoveryError(tc.code, errors.New("upstream-marker "+secret)))
			if recorder.Code != tc.status {
				t.Errorf("status = %d, want %d", recorder.Code, tc.status)
			}
			body := recorder.Body.String()
			if !strings.Contains(body, `"code":"`+tc.code+`"`) {
				t.Errorf("body = %s, want typed code %s", body, tc.code)
			}
			if strings.Contains(body, secret) || strings.Contains(body, "upstream-marker") {
				t.Errorf("error response leaked cause: %s", body)
			}
		})
	}
}
