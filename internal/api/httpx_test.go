package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/org"
)

func TestPersonalAccess(t *testing.T) {
	bob := "usr_bob"
	str := func(s string) *string { return &s }
	cases := []struct {
		name  string
		owner *string
		actor string
		want  bool
	}{
		{"owner sees own", str(bob), bob, true},
		{"someone else", str(bob), "usr_carol", false},
		{"instance admin is no exception", str(bob), "usr_admin", false},
		{"nil owner", nil, bob, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := personalAccess(c.owner, c.actor); got != c.want {
				t.Fatalf("personalAccess() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestDecodeJSON(t *testing.T) {
	t.Run("valid body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"x"}`))
		var v struct {
			Name string `json:"name"`
		}
		if err := decodeJSON(req, &v); err != nil {
			t.Fatalf("decodeJSON() error = %v", err)
		}
		if v.Name != "x" {
			t.Fatalf("Name = %q, want %q", v.Name, "x")
		}
	})
	t.Run("unknown field -> 422 domain error", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"x","bogus":1}`))
		var v struct {
			Name string `json:"name"`
		}
		err := decodeJSON(req, &v)
		var oe *org.Error
		if !errors.As(err, &oe) || oe.Kind != org.ErrInvalid {
			t.Fatalf("decodeJSON() error = %v, want 422 domain error", err)
		}
	})
	t.Run("malformed json -> 422 domain error", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{oops`))
		var v struct {
			Name string `json:"name"`
		}
		err := decodeJSON(req, &v)
		var oe *org.Error
		if !errors.As(err, &oe) || oe.Kind != org.ErrInvalid {
			t.Fatalf("decodeJSON() error = %v, want 422 domain error", err)
		}
	})
	t.Run("trailing content -> 422 domain error", func(t *testing.T) {
		for _, body := range []string{`{"name":"x"} {"name":"y"}`, `{"name":"x"} garbage`} {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			var v struct {
				Name string `json:"name"`
			}
			err := decodeJSON(req, &v)
			var oe *org.Error
			if !errors.As(err, &oe) || oe.Kind != org.ErrInvalid {
				t.Fatalf("decodeJSON(%q) error = %v, want 422 domain error", body, err)
			}
		}
	})
	t.Run("oversized body -> MaxBytesError", func(t *testing.T) {
		big := strings.Repeat("a", 1<<20+16)
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("\""+big+"\""))
		var v struct {
			Name string `json:"name"`
		}
		err := decodeJSON(req, &v)
		var tooLarge *http.MaxBytesError
		if !errors.As(err, &tooLarge) {
			t.Fatalf("decodeJSON() error = %v, want *http.MaxBytesError", err)
		}
	})
}

func TestWriteErrStatus(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
		code string
	}{
		{"not found", org.ErrNotFoundf("nope"), http.StatusNotFound, "not_found"},
		{"no context", org.ErrNoContextf("ctx"), http.StatusConflict, "no_context"},
		{"conflict", org.ErrConflictf("dup"), http.StatusConflict, "conflict"},
		{"invalid", org.ErrInvalidf("bad"), http.StatusUnprocessableEntity, "invalid"},
		{"forbidden", org.ErrForbiddenf("no"), http.StatusForbidden, "forbidden"},
		{"body too large", &http.MaxBytesError{Limit: 1 << 20}, http.StatusRequestEntityTooLarge, "too_large"},
		{"plain error", errors.New("boom"), http.StatusInternalServerError, "internal"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeErr(rec, c.err)
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d", rec.Code, c.want)
			}
			var body struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body.Error.Code != c.code {
				t.Fatalf("code = %q, want %q", body.Error.Code, c.code)
			}
			if c.code == "internal" && body.Error.Message != "internal server error" {
				t.Fatalf("unexpected message leaked: %q", body.Error.Message)
			}
		})
	}
}
