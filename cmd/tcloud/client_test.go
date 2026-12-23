package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTokenDoesNotFollowRedirects(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		leaked = leaked || r.Header.Get("Authorization") != ""
	}))
	defer other.Close()
	first := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer first.Close()
	c, err := newClient(login{URL: first.URL, Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.call(http.MethodGet, "/v1/apps", nil, nil); err == nil {
		t.Error("a redirect was taken for an answer")
	}
	if leaked {
		t.Error("the token was sent to another server")
	}
}
