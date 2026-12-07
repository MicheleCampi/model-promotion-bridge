package mlflow

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

const served = "a09a35458c702b33eeacc393d103063234e8bc28"

// replay answers with a body MLflow 3.15.1 really sent (testdata/README.md).
func replay(t *testing.T, status int, file string) *httptest.Server {
	t.Helper()
	body, err := os.ReadFile("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/2.0/mlflow/registered-models/alias" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestResolvesTheAliasToItsRevision(t *testing.T) {
	srv := replay(t, 200, "alias-production.200.json")
	p, err := NewClient(srv.URL, Credentials{}).Resolve(context.Background(), "qwen2.5-7b-instruct", "production", "hf_revision")
	if err != nil {
		t.Fatal(err)
	}
	if p.Revision != served || p.Version != "1" || p.HFRepo() != "Qwen/Qwen2.5-7B-Instruct" {
		t.Fatalf("got %+v", p)
	}
}

func TestMissingAliasAndModelMeanNothingPromoted(t *testing.T) {
	for _, c := range []struct {
		status int
		file   string
	}{{400, "alias-missing.400.json"}, {404, "model-missing.404.json"}} {
		srv := replay(t, c.status, c.file)
		_, err := NewClient(srv.URL, Credentials{}).Resolve(context.Background(), "m", "staging", "hf_revision")
		if !errors.Is(err, ErrNothingPromoted) || errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s: want only ErrNothingPromoted, got %v", c.file, err)
		}
	}
}

func TestAVersionWithoutTheRevisionTagIsRefused(t *testing.T) {
	srv := replay(t, 200, "alias-production.200.json")
	_, err := NewClient(srv.URL, Credentials{}).Resolve(context.Background(), "qwen2.5-7b-instruct", "production", "no_such_tag")
	if !errors.Is(err, ErrNothingPromoted) {
		t.Fatalf("want ErrNothingPromoted, got %v", err)
	}
}

func TestLatestIsRefusedInAnyCaseWithoutAsking(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	for _, a := range []string{"latest", "Latest", "LATEST"} {
		_, err := NewClient(srv.URL, Credentials{}).Resolve(context.Background(), "m", a, "hf_revision")
		if !errors.Is(err, ErrNothingPromoted) {
			t.Fatalf("%s: got %v", a, err)
		}
	}
	if called {
		t.Fatal("the registry was asked about a reserved alias")
	}
}

// An outage must never read as "nothing promoted": a proxy's bare 404, a 5xx,
// an unknown MLflow error code, a refused connection.
func TestOutagesAreNotNothingPromoted(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"proxy 404 without MLflow body": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "not found", 404) },
		"500":                           func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", 500) },
		"unknown error code": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error_code":"TEMPORARILY_UNAVAILABLE","message":"x"}`))
		},
		"200 that is not a model version": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`<html>login</html>`)) },
	}
	for name, h := range cases {
		srv := httptest.NewServer(h)
		_, err := NewClient(srv.URL, Credentials{}).Resolve(context.Background(), "m", "production", "hf_revision")
		srv.Close()
		if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNothingPromoted) {
			t.Fatalf("%s: want only ErrUnavailable, got %v", name, err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	if _, err := NewClient("http://"+addr, Credentials{}).Resolve(context.Background(), "m", "production", "hf_revision"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("refused connection: got %v", err)
	}
}

func TestCredentialsAreSent(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		http.Error(w, "", 500)
	}))
	defer srv.Close()
	ctx := context.Background()
	_, _ = NewClient(srv.URL, Credentials{Token: "t0k"}).Resolve(ctx, "m", "p", "r")
	_, _ = NewClient(srv.URL, Credentials{Username: "u", Password: "p"}).Resolve(ctx, "m", "p", "r")
	if got[0] != "Bearer t0k" || !strings.HasPrefix(got[1], "Basic ") {
		t.Fatalf("got %q", got)
	}
}
