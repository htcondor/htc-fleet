package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandler(t *testing.T) {
	s := httptest.NewServer(Handler("26.7.8.50"))
	defer s.Close()
	resp, err := http.Get(s.URL + "/v2/") //nolint:noctx // a test's own server
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized ||
		resp.Header.Get("WWW-Authenticate") != `Bearer realm="http://26.7.8.50/token",service="x"` ||
		resp.Header.Get("Docker-Distribution-Api-Version") != "registry/2.0" || resp.ContentLength != 0 {
		t.Errorf("%d %v", resp.StatusCode, resp.Header)
	}
}
