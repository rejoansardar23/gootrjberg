package api

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
)

func TestApi_Validate_Auth(t *testing.T) {
	base := func() *Api {
		return &Api{port: 3000, rootPath: "/", correlationIdHeader: "Gotenberg-Trace", archiveCfg: archiveConfig{maxEntries: 10000, maxRatio: 100}}
	}

	for _, tc := range []struct {
		scenario string
		mutate   func(*Api)
		wantErr  string // substring expected in the error, "" means no error
	}{
		{"no auth", func(*Api) {}, ""},
		{"basic auth only", func(a *Api) { a.basicAuthUsername = "foo" }, ""},
		{
			"oidc auth valid",
			func(a *Api) {
				a.oidcEnabled = true
				a.oidcIssuer = "https://tenant.example.com/"
				a.oidcAudience = "gotenberg"
			},
			"",
		},
		{
			"basic and oidc are mutually exclusive",
			func(a *Api) {
				a.basicAuthUsername = "foo"
				a.oidcEnabled = true
				a.oidcIssuer = "https://tenant.example.com/"
				a.oidcAudience = "gotenberg"
			},
			"cannot both be enabled",
		},
		{
			"oidc missing issuer",
			func(a *Api) { a.oidcEnabled = true; a.oidcAudience = "gotenberg" },
			"issuer must not be empty",
		},
		{
			"oidc missing audience",
			func(a *Api) { a.oidcEnabled = true; a.oidcIssuer = "https://tenant.example.com/" },
			"audience must not be empty",
		},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			a := base()
			tc.mutate(a)

			err := a.Validate()

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want a substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestApi_Validate_Routes(t *testing.T) {
	noop := func(c *echo.Context) error { return c.NoContent(http.StatusOK) }
	base := func() *Api {
		return &Api{
			port:                3000,
			rootPath:            "/",
			correlationIdHeader: "Gotenberg-Trace",
			archiveCfg:          archiveConfig{maxEntries: 10000, maxRatio: 100},
		}
	}

	for _, tc := range []struct {
		scenario string
		routes   []Route
		wantErr  string
	}{
		{
			scenario: "same path with different methods is allowed",
			routes: []Route{
				{Method: http.MethodPost, Path: "/api/v2/items", Handler: noop},
				{Method: http.MethodGet, Path: "/api/v2/items", Handler: noop},
			},
		},
		{
			scenario: "same path and same method is rejected",
			routes: []Route{
				{Method: http.MethodPost, Path: "/api/v2/items", Handler: noop},
				{Method: http.MethodPost, Path: "/api/v2/items", Handler: noop},
			},
			wantErr: "already registered",
		},
		{
			scenario: "reserved health path is rejected",
			routes: []Route{
				{Method: http.MethodGet, Path: "/health", Handler: noop},
			},
			wantErr: "already registered",
		},
		{
			scenario: "reserved healthz path is rejected",
			routes: []Route{
				{Method: http.MethodGet, Path: "/healthz", Handler: noop},
			},
			wantErr: "already registered",
		},
		{
			scenario: "reserved version path is rejected",
			routes: []Route{
				{Method: http.MethodGet, Path: "/version", Handler: noop},
			},
			wantErr: "already registered",
		},
		{
			scenario: "reserved debug path is rejected",
			routes: []Route{
				{Method: http.MethodGet, Path: "/debug", Handler: noop},
			},
			wantErr: "already registered",
		},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			a := base()
			a.routes = tc.routes

			err := a.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestApi_HealthzAlias(t *testing.T) {
	a := &Api{
		port:                             0,
		bindIp:                           "127.0.0.1",
		rootPath:                         "/",
		timeout:                          5 * time.Second,
		startTimeout:                     5 * time.Second,
		correlationIdHeader:              "Gotenberg-Trace",
		disableHealthCheckRouteTelemetry: true,
		logger:                           slog.New(slog.DiscardHandler),
	}

	if err := a.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = a.Stop(ctx)
	})

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/health"},
		{http.MethodHead, "/health"},
		{http.MethodGet, "/healthz"},
		{http.MethodHead, "/healthz"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			a.srv.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s status = %d, want %d", tc.method, tc.path, rec.Code, http.StatusOK)
			}
		})
	}
}

func TestApi_warnInsecureDebugRoute(t *testing.T) {
	for _, tc := range []struct {
		scenario     string
		api          *Api
		expectWarn   bool
		expectFields []string
	}{
		{
			scenario:     "debug route on with no auth warns",
			api:          &Api{enableDebugRoute: true},
			expectWarn:   true,
			expectFields: []string{"--api-enable-debug-route", "API_ENABLE_DEBUG_ROUTE", "--api-enable-basic-auth", "API_ENABLE_BASIC_AUTH", "--api-enable-oidc-auth", "API_ENABLE_OIDC_AUTH"},
		},
		{
			scenario:   "debug route off is silent",
			api:        &Api{enableDebugRoute: false},
			expectWarn: false,
		},
		{
			scenario:   "basic auth silences it",
			api:        &Api{enableDebugRoute: true, basicAuthUsername: "foo"},
			expectWarn: false,
		},
		{
			scenario:   "oidc silences it",
			api:        &Api{enableDebugRoute: true, oidcEnabled: true},
			expectWarn: false,
		},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			buf := new(bytes.Buffer)
			tc.api.logger = slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

			tc.api.warnInsecureDebugRoute()

			logged := buf.String()
			if !tc.expectWarn {
				if logged != "" {
					t.Fatalf("expected no warning, got: %s", logged)
				}
				return
			}

			if logged == "" {
				t.Fatal("expected a warning, got none")
			}
			// Every flag named must carry its environment variable.
			for _, want := range tc.expectFields {
				if !strings.Contains(logged, want) {
					t.Fatalf("warning does not mention %q: %s", want, logged)
				}
			}
			if strings.Contains(logged, "—") {
				t.Fatalf("warning must not contain an em dash: %s", logged)
			}
		})
	}
}

// The warning reads a.logger, which is nil until Provision assigns it.
func TestApi_warnInsecureDebugRoute_NilLoggerDoesNotPanic(t *testing.T) {
	api := Api{enableDebugRoute: true}
	api.warnInsecureDebugRoute()
}

func TestSpanServerName(t *testing.T) {
	for _, tc := range []struct {
		bindIp string
		want   string
	}{
		{"", ""},
		{"0.0.0.0", ""},
		{"::", ""},
		{"127.0.0.1", "127.0.0.1:3000"},
		{"::1", "[::1]:3000"},
	} {
		t.Run(tc.bindIp, func(t *testing.T) {
			if got := spanServerName(tc.bindIp, 3000); got != tc.want {
				t.Errorf("spanServerName(%q, 3000) = %q, want %q", tc.bindIp, got, tc.want)
			}
		})
	}
}
