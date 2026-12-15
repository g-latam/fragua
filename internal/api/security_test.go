package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/g-latam/fragua/internal/state"
)

const testBearerToken = "fragua-local-test-token-0123456789abcdef"

func TestValidateLoopbackAddr(t *testing.T) {
	valid := []string{
		"127.0.0.1:8080",
		"127.0.0.1:0",
		"127.0.0.1:65535",
		"[::1]:8080",
		"[::1]:0",
		"localhost:8080",
		"LOCALHOST:9090",
		"LocalHost:1",
	}
	for _, addr := range valid {
		if err := ValidateLoopbackAddr(addr); err != nil {
			t.Errorf("ValidateLoopbackAddr(%q) = %v, want nil", addr, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		":8080",
		"0.0.0.0:8080",
		"[::]:8080",
		"[::0]:8080",
		"192.168.1.10:8080",
		"10.0.0.5:8080",
		"172.16.0.1:8080",
		"8.8.8.8:8080",
		"example.com:8080",
		"evil.localhost:8080",
		"localhost.evil.example:8080",
		"127.0.0.1.nip.io:8080",
		"127.0.0.2:8080",
		"[::ffff:127.0.0.1]:8080",
		"[fe80::1%en0]:8080",
		"127.0.0.1",
		"localhost",
		"127.0.0.1:",
		"127.0.0.1:abc",
		"127.0.0.1:-1",
		"127.0.0.1:65536",
		"http://127.0.0.1:8080",
		" 127.0.0.1:8080",
		"127.0.0.1:8080 ",
	}
	for _, addr := range invalid {
		err := ValidateLoopbackAddr(addr)
		if !errors.Is(err, ErrNonLoopbackAddress) {
			t.Errorf("ValidateLoopbackAddr(%q) = %v, want ErrNonLoopbackAddress", addr, err)
		}
	}
}

func TestAuthConfigValidate(t *testing.T) {
	valid := []AuthConfig{
		{BearerToken: strings.Repeat("a", MinBearerTokenLength)},
		{BearerToken: testBearerToken},
	}
	for _, cfg := range valid {
		if err := cfg.Validate(); err != nil {
			t.Errorf("AuthConfig.Validate(%q) = %v, want nil", cfg.BearerToken, err)
		}
	}

	invalid := []AuthConfig{
		{BearerToken: ""},
		{BearerToken: "                        "},
		{BearerToken: "short-token"},
		{BearerToken: strings.Repeat("a", MinBearerTokenLength-1)},
		{BearerToken: " " + strings.Repeat("a", MinBearerTokenLength)},
		{BearerToken: strings.Repeat("a", MinBearerTokenLength) + "\n"},
		{BearerToken: strings.Repeat("a", 12) + "\t" + strings.Repeat("b", 12)},
		{BearerToken: strings.Repeat("a", 12) + " " + strings.Repeat("b", 12)},
	}
	for _, cfg := range invalid {
		err := cfg.Validate()
		if !errors.Is(err, ErrInvalidAuthConfig) {
			t.Errorf("AuthConfig.Validate(%q) = %v, want ErrInvalidAuthConfig", cfg.BearerToken, err)
		}
	}
}

func TestConstantTimeBearerMatch(t *testing.T) {
	if !constantTimeBearerMatch("Bearer "+testBearerToken, testBearerToken) {
		t.Fatal("expected exact Bearer token match to return true")
	}
	cases := []struct {
		header   string
		expected string
	}{
		{"", testBearerToken},
		{"Bearer ", testBearerToken},
		{"Bearer wrong-token-0123456789abcdef", testBearerToken},
		{"Bearer " + testBearerToken + "x", testBearerToken},
		{"Basic " + testBearerToken, testBearerToken},
		{"bearer " + testBearerToken, testBearerToken},
		{testBearerToken, testBearerToken},
		{"Bearer " + testBearerToken, ""},
		{"Bearer ", ""},
	}
	for _, tc := range cases {
		if constantTimeBearerMatch(tc.header, tc.expected) {
			t.Errorf("constantTimeBearerMatch(%q, %q) = true, want false", tc.header, tc.expected)
		}
	}
}

func TestValidateHumanActor(t *testing.T) {
	if err := ValidateHumanActor(state.ActorHuman); err != nil {
		t.Fatalf("ValidateHumanActor(human) = %v, want nil", err)
	}
	for _, actorType := range []state.ActorType{
		state.ActorModel,
		state.ActorAgent,
		state.ActorSystem,
		"",
		"bot",
		"HUMAN",
	} {
		err := ValidateHumanActor(actorType)
		if !errors.Is(err, ErrSelfApprovalForbidden) {
			t.Errorf("ValidateHumanActor(%q) = %v, want ErrSelfApprovalForbidden", actorType, err)
		}
	}
}

func TestSecurityMiddleware(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"ok":    "true",
			"actor": ActorFromContext(r.Context()),
		})
	})

	mw, err := SecurityMiddleware(AuthConfig{BearerToken: testBearerToken})
	if err != nil {
		t.Fatalf("SecurityMiddleware failed: %v", err)
	}
	handler := mw(okHandler)

	t.Run("anonymous local GET rejected with 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/projects/fragua/tasks", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("WWW-Authenticate"); !strings.HasPrefix(got, "Bearer ") {
			t.Fatalf("WWW-Authenticate = %q, want Bearer realm header", got)
		}
	})

	t.Run("wrong bearer token rejected with 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/projects/fragua/tasks", nil)
		req.Header.Set("Authorization", "Bearer wrong-token-0123456789abcdef012345")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("valid bearer token and loopback hosts succeed with security headers", func(t *testing.T) {
		for _, host := range []string{"127.0.0.1:8080", "127.0.0.1", "localhost:8080", "localhost", "[::1]:8080", "[::1]"} {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/projects/fragua/tasks", nil)
			req.Host = host
			req.Header.Set("Authorization", "Bearer "+testBearerToken)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("host %q: status = %d, want 200; body=%s", host, rec.Code, rec.Body.String())
			}
			if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("host %q: missing X-Content-Type-Options: nosniff", host)
			}
			if rec.Header().Get("X-Frame-Options") != "DENY" {
				t.Errorf("host %q: missing X-Frame-Options: DENY", host)
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("host %q: missing Cache-Control: no-store", host)
			}
			if rec.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Errorf("host %q: must never set Access-Control-Allow-Origin", host)
			}
		}
	})

	t.Run("DNS rebinding Host headers rejected with 403", func(t *testing.T) {
		badHosts := []string{
			"evil.example",
			"evil.example:8080",
			"127.0.0.1.evil.example",
			"localhost.evil.example:8080",
			"evil.localhost:8080",
			"0.0.0.0:8080",
			"[::]:8080",
			"192.168.1.5:8080",
			"",
			"127.0.0.1:99999",
		}
		for _, host := range badHosts {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/projects/fragua/tasks", nil)
			req.Host = host
			req.Header.Set("Authorization", "Bearer "+testBearerToken)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("host %q: status = %d, want 403", host, rec.Code)
			}
		}
	})

	t.Run("cross-origin Origin header rejected with 403", func(t *testing.T) {
		badOrigins := []string{
			"https://evil.example",
			"http://evil.example:8080",
			"null",
			"http://127.0.0.1.evil.example",
			"http://evil.localhost:3000",
			"file:///etc/passwd",
			"http://user@127.0.0.1:8080",
			"http://127.0.0.1:8080/path",
		}
		for _, origin := range badOrigins {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/projects/fragua/tasks/t1/approvals/plan", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+testBearerToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Fragua-Actor", "seto")
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("origin %q: status = %d, want 403; body=%s", origin, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("loopback Origin header allowed on POST", func(t *testing.T) {
		for _, origin := range []string{"http://127.0.0.1:3000", "http://localhost:5173", "http://[::1]:8080", "https://localhost:8443"} {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/projects/fragua/tasks/t1/approvals/plan", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+testBearerToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Fragua-Actor", "seto")
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("origin %q: status = %d, want 200; body=%s", origin, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("Sec-Fetch-Site cross-site rejected with 403", func(t *testing.T) {
		for _, val := range []string{"cross-site", "CROSS-SITE", "unknown-value"} {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/projects/fragua/tasks/t1/approvals/plan", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+testBearerToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Fragua-Actor", "seto")
			req.Header.Set("Sec-Fetch-Site", val)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("Sec-Fetch-Site %q: status = %d, want 403", val, rec.Code)
			}
		}
		for _, val := range []string{"same-origin", "same-site", "none"} {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/projects/fragua/tasks/t1/approvals/plan", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+testBearerToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Fragua-Actor", "seto")
			req.Header.Set("Sec-Fetch-Site", val)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("Sec-Fetch-Site %q: status = %d, want 200", val, rec.Code)
			}
		}
	})

	t.Run("mutating requests require application/json Content-Type and non-empty X-Fragua-Actor", func(t *testing.T) {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			// Missing Content-Type -> 415.
			req := httptest.NewRequest(method, "http://127.0.0.1:8080/api/v1/test", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+testBearerToken)
			req.Header.Set("X-Fragua-Actor", "seto")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("%s missing Content-Type: status = %d, want 415", method, rec.Code)
			}

			// Form Content-Type -> 415.
			req = httptest.NewRequest(method, "http://127.0.0.1:8080/api/v1/test", strings.NewReader(`a=1`))
			req.Header.Set("Authorization", "Bearer "+testBearerToken)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("X-Fragua-Actor", "seto")
			rec = httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("%s form Content-Type: status = %d, want 415", method, rec.Code)
			}

			// Missing X-Fragua-Actor -> 400.
			req = httptest.NewRequest(method, "http://127.0.0.1:8080/api/v1/test", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+testBearerToken)
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
			rec = httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s missing X-Fragua-Actor: status = %d, want 400", method, rec.Code)
			}

			// Valid Content-Type + X-Fragua-Actor -> 200 with actor in context.
			req = httptest.NewRequest(method, "http://127.0.0.1:8080/api/v1/test", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+testBearerToken)
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
			req.Header.Set("X-Fragua-Actor", "seto")
			rec = httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("%s valid headers: status = %d, want 200; body=%s", method, rec.Code, rec.Body.String())
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["actor"] != "seto" {
				t.Errorf("%s actor in context = %q (err=%v), want seto", method, body["actor"], err)
			}
		}
	})

	t.Run("SecurityMiddleware fails closed on weak AuthConfig", func(t *testing.T) {
		if _, err := SecurityMiddleware(AuthConfig{BearerToken: "too-short"}); !errors.Is(err, ErrInvalidAuthConfig) {
			t.Fatalf("SecurityMiddleware weak token err = %v, want ErrInvalidAuthConfig", err)
		}
	})
}
