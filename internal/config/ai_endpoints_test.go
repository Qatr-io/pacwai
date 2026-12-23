package config

import "testing"

func TestCanonicalAIBaseURL(t *testing.T) {
	valid := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "root",
			raw:  "https://gw.example",
			want: "https://gw.example",
		},
		{
			name: "root with whitespace and trailing slash",
			raw:  "  https://gw.example/  ",
			want: "https://gw.example",
		},
		{
			name: "v1 path",
			raw:  "https://gw.example/v1",
			want: "https://gw.example/v1",
		},
		{
			name: "nested API path with trailing slash",
			raw:  "https://gw.example/api/v1/",
			want: "https://gw.example/api/v1",
		},
		{
			name: "models path is valid for AI endpoints",
			raw:  "https://gw.example/models",
			want: "https://gw.example/models",
		},
		{
			name: "uppercase scheme and host with default HTTPS port",
			raw:  "HTTPS://GW.Example:443/v1/",
			want: "https://gw.example/v1",
		},
		{
			name: "non-default port is preserved",
			raw:  "https://gw.example:8443/api/v1/",
			want: "https://gw.example:8443/api/v1",
		},
	}

	for _, tc := range valid {
		t.Run("accepts "+tc.name, func(t *testing.T) {
			got, err := CanonicalAIBaseURL(tc.raw)
			if err != nil {
				t.Fatalf("CanonicalAIBaseURL(%q) = %v, want nil", tc.raw, err)
			}
			if got == nil {
				t.Fatalf("CanonicalAIBaseURL(%q) = nil, want %q", tc.raw, tc.want)
			}
			if got.String() != tc.want {
				t.Fatalf("CanonicalAIBaseURL(%q) = %q, want %q", tc.raw, got.String(), tc.want)
			}

			again, err := CanonicalAIBaseURL(got.String())
			if err != nil {
				t.Fatalf("CanonicalAIBaseURL(%q) = %v, want idempotent canonical output", got.String(), err)
			}
			if again == nil || again.String() != got.String() {
				t.Fatalf("CanonicalAIBaseURL(%q) changed canonical output: %q -> %q", got.String(), got.String(), again.String())
			}
		})
	}

	invalid := []string{
		"",
		"   ",
		"http://gw.example/v1",
		"https://user:pass@gw.example/v1",
		"https:opaque",
		"https://gw.example/v1?a=b",
		"https://gw.example/v1?",
		"https://gw.example/v1#fragment",
		"https://gw.example/v1#",
		"https://gw.example/v%61",
		`https://gw.example/v1\models`,
		"https://gw.example/./v1",
		"https://gw.example/../v1",
		"https://gw.exämple/v1",
		"https://gw.example:65536/v1",
		"https://gw.example:notaport/v1",
		"https://gw.example/v 1",
	}
	for _, raw := range invalid {
		t.Run("rejects "+raw, func(t *testing.T) {
			got, err := CanonicalAIBaseURL(raw)
			if err == nil {
				t.Fatalf("CanonicalAIBaseURL(%q) = %v, want an error", raw, got)
			}
		})
	}
}

func TestModelDiscoveryBaseURL(t *testing.T) {
	t.Run("still accepts HTTP", func(t *testing.T) {
		got, err := ModelDiscoveryBaseURL("HTTP://GW.Example:80/v1/")
		if err != nil {
			t.Fatalf("ModelDiscoveryBaseURL(%q) = %v, want nil", "HTTP://GW.Example:80/v1/", err)
		}
		if got == nil {
			t.Fatal("ModelDiscoveryBaseURL(...) = nil, want the canonical HTTP URL")
		}
		if want := "http://gw.example/v1"; got.String() != want {
			t.Fatalf("ModelDiscoveryBaseURL(...) = %q, want %q", got.String(), want)
		}
	})

	t.Run("still rejects a base ending in /models", func(t *testing.T) {
		got, err := ModelDiscoveryBaseURL("https://gw.example/v1/models/")
		if err == nil {
			t.Fatalf("ModelDiscoveryBaseURL(%q) = %v, want an error", "https://gw.example/v1/models/", got)
		}
	})
}
