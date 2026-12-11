package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func gatewayAuthTestEnv(t *testing.T, value string) {
	t.Helper()
	t.Setenv("MC_GATEWAY_AUTH", value)
}

func TestTrimGatewayAuthRejectsWithoutHeaders(t *testing.T) {
	gatewayAuthTestEnv(t, "on")
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := trimGatewayAuth(next)

	for _, path := range []string{"/", "/api/tracks", "/index.html"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: 期望 403，得到 %d", path, rec.Code)
		}
	}
}

func TestTrimGatewayAuthPassesGatewayHeaders(t *testing.T) {
	gatewayAuthTestEnv(t, "on")
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := trimGatewayAuth(next)

	for _, header := range []string{"X-Trim-Userid", "X-Trim-Username"} {
		req := httptest.NewRequest(http.MethodGet, "/api/tracks", nil)
		req.Header.Set(header, "1000")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: 期望 200，得到 %d", header, rec.Code)
		}
	}
}

func TestTrimGatewayAuthExemptsHealthz(t *testing.T) {
	gatewayAuthTestEnv(t, "on")
	rec := httptest.NewRecorder()
	trimGatewayAuth(http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("/healthz: 期望透传到下一个处理器（404），得到 %d", rec.Code)
	}
}

func TestTrimGatewayAuthOffDisablesCheck(t *testing.T) {
	gatewayAuthTestEnv(t, "off")
	rec := httptest.NewRecorder()
	trimGatewayAuth(http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tracks", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("MC_GATEWAY_AUTH=off: 期望校验关闭（404 透传），得到 %d", rec.Code)
	}
}
