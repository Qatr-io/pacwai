package api

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/Qatr-io/pacwai/internal/config"
	"github.com/Qatr-io/pacwai/internal/models"
)

func TestBuildAIProxyUpstreamURL(t *testing.T) {
	t.Run("valid routes and canonical bases", func(t *testing.T) {
		cases := []struct {
			name         string
			rawBase      string
			route        string
			providerType string
			want         string
		}{
			{
				name:         "messages under v1",
				rawBase:      "https://gw.example/v1",
				route:        "messages",
				providerType: models.ProviderTypeAnthropic,
				want:         "https://gw.example/v1/messages",
			},
			{
				name:         "messages does not add another v1",
				rawBase:      "HTTPS://GW.Example:443/v1/",
				route:        "messages",
				providerType: models.ProviderTypeAnthropic,
				want:         "https://gw.example/v1/messages",
			},
			{
				name:         "messages supports an Anthropic base without v1",
				rawBase:      "https://api.anthropic.com/api",
				route:        "messages",
				providerType: models.ProviderTypeAnthropic,
				want:         "https://api.anthropic.com/api/messages",
			},
			{
				name:         "responses preserves a nested base",
				rawBase:      "https://gw.example/api/v1/",
				route:        "responses",
				providerType: models.ProviderTypeOpenAI,
				want:         "https://gw.example/api/v1/responses",
			},
			{
				name:         "chat completions under v1",
				rawBase:      "https://gw.example/v1",
				route:        "chat/completions",
				providerType: models.ProviderTypeOpenAICompatible,
				want:         "https://gw.example/v1/chat/completions",
			},
			{
				name:         "chat completions at a root base does not add v1",
				rawBase:      "https://gw.example",
				route:        "chat/completions",
				providerType: models.ProviderTypeOther,
				want:         "https://gw.example/chat/completions",
			},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				got, err := buildAIProxyUpstreamURL(tc.rawBase, tc.route, tc.providerType)
				if err != nil {
					t.Fatalf("buildAIProxyUpstreamURL(%q, %q, %q) = %v, want nil", tc.rawBase, tc.route, tc.providerType, err)
				}
				if got == nil {
					t.Fatalf("buildAIProxyUpstreamURL(%q, %q, %q) = nil, want %q", tc.rawBase, tc.route, tc.providerType, tc.want)
				}
				if got.String() != tc.want {
					t.Fatalf("buildAIProxyUpstreamURL(%q, %q, %q) = %q, want %q", tc.rawBase, tc.route, tc.providerType, got.String(), tc.want)
				}

				canonicalBase, err := config.CanonicalAIBaseURL(tc.rawBase)
				if err != nil {
					t.Fatalf("config.CanonicalAIBaseURL(%q) = %v, want nil", tc.rawBase, err)
				}
				again, err := buildAIProxyUpstreamURL(canonicalBase.String(), tc.route, tc.providerType)
				if err != nil {
					t.Fatalf("buildAIProxyUpstreamURL(%q, %q, %q) = %v, want nil for canonical base", canonicalBase.String(), tc.route, tc.providerType, err)
				}
				if again == nil || again.String() != got.String() {
					gotString := "<nil>"
					if got != nil {
						gotString = got.String()
					}
					againString := "<nil>"
					if again != nil {
						againString = again.String()
					}
					t.Fatalf("canonical base output changed: first %q, canonical input %q", gotString, againString)
				}
			})
		}
	})

	t.Run("invalid combinations and bases", func(t *testing.T) {
		cases := []struct {
			name         string
			rawBase      string
			route        string
			providerType string
		}{
			{name: "empty base", rawBase: "", route: "messages", providerType: models.ProviderTypeAnthropic},
			{name: "root Anthropic base", rawBase: "https://gw.example", route: "messages", providerType: models.ProviderTypeAnthropic},
			{name: "empty-path Anthropic base", rawBase: "https://gw.example/", route: "messages", providerType: models.ProviderTypeAnthropic},
			{name: "HTTP base", rawBase: "http://gw.example/v1", route: "messages", providerType: models.ProviderTypeAnthropic},
			{name: "userinfo base", rawBase: "https://user@gw.example/v1", route: "messages", providerType: models.ProviderTypeAnthropic},
			{name: "query base", rawBase: "https://gw.example/v1?debug=1", route: "messages", providerType: models.ProviderTypeAnthropic},
			{name: "fragment base", rawBase: "https://gw.example/v1#route", route: "messages", providerType: models.ProviderTypeAnthropic},
			{name: "encoded path base", rawBase: "https://gw.example/v%31", route: "messages", providerType: models.ProviderTypeAnthropic},
			{name: "current-directory path base", rawBase: "https://gw.example/./v1", route: "messages", providerType: models.ProviderTypeAnthropic},
			{name: "parent-directory path base", rawBase: "https://gw.example/../v1", route: "messages", providerType: models.ProviderTypeAnthropic},
			{name: "double-slash path base", rawBase: "https://gw.example//v1", route: "messages", providerType: models.ProviderTypeAnthropic},

			{name: "messages for OpenAI", rawBase: "https://gw.example/v1", route: "messages", providerType: models.ProviderTypeOpenAI},
			{name: "messages for OpenAI compatible", rawBase: "https://gw.example/v1", route: "messages", providerType: models.ProviderTypeOpenAICompatible},
			{name: "messages for other", rawBase: "https://gw.example/v1", route: "messages", providerType: models.ProviderTypeOther},
			{name: "responses for Anthropic", rawBase: "https://gw.example/v1", route: "responses", providerType: models.ProviderTypeAnthropic},
			{name: "responses for OpenAI compatible", rawBase: "https://gw.example/v1", route: "responses", providerType: models.ProviderTypeOpenAICompatible},
			{name: "responses for other", rawBase: "https://gw.example/v1", route: "responses", providerType: models.ProviderTypeOther},
			{name: "chat completions for Anthropic", rawBase: "https://gw.example/v1", route: "chat/completions", providerType: models.ProviderTypeAnthropic},
			{name: "chat completions for OpenAI", rawBase: "https://gw.example/v1", route: "chat/completions", providerType: models.ProviderTypeOpenAI},

			{name: "unknown route", rawBase: "https://gw.example/v1", route: "embeddings", providerType: models.ProviderTypeOpenAI},
			{name: "absolute route", rawBase: "https://gw.example/v1", route: "/messages", providerType: models.ProviderTypeAnthropic},
			{name: "trailing-slash route", rawBase: "https://gw.example/v1", route: "messages/", providerType: models.ProviderTypeAnthropic},
			{name: "empty route", rawBase: "https://gw.example/v1", route: "", providerType: models.ProviderTypeOpenAI},
			{name: "unknown provider", rawBase: "https://gw.example/v1", route: "responses", providerType: "gemini"},
			{name: "empty provider", rawBase: "https://gw.example/v1", route: "responses", providerType: ""},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				got, err := buildAIProxyUpstreamURL(tc.rawBase, tc.route, tc.providerType)
				if err == nil {
					t.Fatalf("buildAIProxyUpstreamURL(%q, %q, %q) = %v, want an error", tc.rawBase, tc.route, tc.providerType, got)
				}
			})
		}
	})
}

func TestPrepareAIProxyUpstreamHeaders(t *testing.T) {
	newIncomingHeaders := func() http.Header {
		header := http.Header{}
		header.Set("Content-Type", "application/json")
		header.Set("Accept", "application/json")
		header.Set("anthropic-version", "incoming-version")
		header.Set("anthropic-beta", "incoming-beta")
		header.Set("Authorization", "Bearer incoming-credential")
		header.Set("X-Api-Key", "incoming-api-key")
		header.Set("Cookie", "session=incoming")
		header.Set("Host", "client.example")
		header.Set("X-Forwarded-For", "203.0.113.10")
		header.Set("X-Forwarded-Host", "client.example")
		header.Set("X-Forwarded-Proto", "https")
		header.Set("Forwarded", "for=203.0.113.10;host=client.example;proto=https")
		header.Set("Connection", "X-Trace, Keep-Alive")
		header.Set("X-Trace", "incoming-trace")
		header.Set("Keep-Alive", "timeout=5")
		header.Set("Proxy-Authorization", "Bearer incoming-proxy")
		header.Set("Te", "trailers")
		header.Set("Trailer", "X-Done")
		header.Set("Upgrade", "websocket")
		return header
	}

	t.Run("copies only the forwardable allowlist and injects current auth", func(t *testing.T) {
		cases := []struct {
			name         string
			providerType string
			credential   string
			keyless      bool
			want         http.Header
		}{
			{
				name:         "Anthropic uses x-api-key",
				providerType: models.ProviderTypeAnthropic,
				credential:   "anthropic-current-credential",
				want: http.Header{
					"Content-Type":      []string{"application/json"},
					"Accept":            []string{"application/json"},
					"Anthropic-Version": []string{"incoming-version"},
					"Anthropic-Beta":    []string{"incoming-beta"},
					"X-Api-Key":         []string{"anthropic-current-credential"},
				},
			},
			{
				name:         "OpenAI uses bearer auth",
				providerType: models.ProviderTypeOpenAI,
				credential:   "openai-current-credential",
				want: http.Header{
					"Content-Type":      []string{"application/json"},
					"Accept":            []string{"application/json"},
					"Anthropic-Version": []string{"incoming-version"},
					"Anthropic-Beta":    []string{"incoming-beta"},
					"Authorization":     []string{"Bearer openai-current-credential"},
				},
			},
			{
				name:         "OpenAI compatible uses bearer auth",
				providerType: models.ProviderTypeOpenAICompatible,
				credential:   "compatible-current-credential",
				want: http.Header{
					"Content-Type":      []string{"application/json"},
					"Accept":            []string{"application/json"},
					"Anthropic-Version": []string{"incoming-version"},
					"Anthropic-Beta":    []string{"incoming-beta"},
					"Authorization":     []string{"Bearer compatible-current-credential"},
				},
			},
			{
				name:         "other uses bearer auth",
				providerType: models.ProviderTypeOther,
				credential:   "other-current-credential",
				want: http.Header{
					"Content-Type":      []string{"application/json"},
					"Accept":            []string{"application/json"},
					"Anthropic-Version": []string{"incoming-version"},
					"Anthropic-Beta":    []string{"incoming-beta"},
					"Authorization":     []string{"Bearer other-current-credential"},
				},
			},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				in := newIncomingHeaders()
				before := in.Clone()

				got, err := prepareAIProxyUpstreamHeaders(in, tc.providerType, tc.credential, tc.keyless)
				if err != nil {
					t.Fatalf("prepareAIProxyUpstreamHeaders() = %v, want nil", err)
				}
				if got == nil {
					t.Fatal("prepareAIProxyUpstreamHeaders() = nil, want an empty-or-populated header map")
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("prepareAIProxyUpstreamHeaders() = %#v, want %#v", got, tc.want)
				}
				if !reflect.DeepEqual(in, before) {
					t.Fatalf("input headers were mutated: before %#v, after %#v", before, in)
				}
			})
		}
	})

	t.Run("keyless supported providers receive no upstream auth", func(t *testing.T) {
		providers := []string{
			models.ProviderTypeAnthropic,
			models.ProviderTypeOpenAI,
			models.ProviderTypeOpenAICompatible,
			models.ProviderTypeOther,
		}
		want := http.Header{
			"Content-Type":      []string{"application/json"},
			"Accept":            []string{"application/json"},
			"Anthropic-Version": []string{"incoming-version"},
			"Anthropic-Beta":    []string{"incoming-beta"},
		}

		for _, providerType := range providers {
			providerType := providerType
			t.Run(providerType, func(t *testing.T) {
				in := newIncomingHeaders()
				before := in.Clone()

				got, err := prepareAIProxyUpstreamHeaders(in, providerType, "", true)
				if err != nil {
					t.Fatalf("prepareAIProxyUpstreamHeaders(keyless) = %v, want nil", err)
				}
				if got == nil {
					t.Fatal("prepareAIProxyUpstreamHeaders(keyless) = nil, want a header map")
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("prepareAIProxyUpstreamHeaders(keyless) = %#v, want %#v", got, want)
				}
				if !reflect.DeepEqual(in, before) {
					t.Fatalf("input headers were mutated: before %#v, after %#v", before, in)
				}
			})
		}
	})

	t.Run("rejects unsupported providers and missing credentials", func(t *testing.T) {
		cases := []struct {
			name         string
			providerType string
			credential   string
			keyless      bool
		}{
			{name: "unsupported non-keyless provider", providerType: "gemini", credential: "credential"},
			{name: "empty non-keyless provider", providerType: "", credential: "credential"},
			{name: "unsupported keyless provider", providerType: "gemini", keyless: true},
			{name: "Anthropic missing credential", providerType: models.ProviderTypeAnthropic},
			{name: "OpenAI missing credential", providerType: models.ProviderTypeOpenAI},
			{name: "OpenAI compatible missing credential", providerType: models.ProviderTypeOpenAICompatible},
			{name: "other missing credential", providerType: models.ProviderTypeOther},
			{name: "Anthropic keyless with credential", providerType: models.ProviderTypeAnthropic, credential: "accidental-credential", keyless: true},
			{name: "OpenAI keyless with credential", providerType: models.ProviderTypeOpenAI, credential: "accidental-credential", keyless: true},
			{name: "OpenAI compatible keyless with credential", providerType: models.ProviderTypeOpenAICompatible, credential: "accidental-credential", keyless: true},
			{name: "other keyless with credential", providerType: models.ProviderTypeOther, credential: "accidental-credential", keyless: true},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				in := newIncomingHeaders()
				before := in.Clone()

				got, err := prepareAIProxyUpstreamHeaders(in, tc.providerType, tc.credential, tc.keyless)
				if err == nil {
					t.Fatalf("prepareAIProxyUpstreamHeaders(%q, %q, %t) = %v, want an error", tc.providerType, tc.credential, tc.keyless, got)
				}
				if !reflect.DeepEqual(in, before) {
					t.Fatalf("input headers were mutated on error: before %#v, after %#v", before, in)
				}
			})
		}
	})
}
