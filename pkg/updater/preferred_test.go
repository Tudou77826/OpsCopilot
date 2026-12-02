package updater

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckPreferredRacesAndPicksNewerVersion(t *testing.T) {
	githubNewer := &UpdateStatus{Source: "github", LatestVer: "v1.12.6"}
	intranetStale := &UpdateStatus{Source: "intranet", LatestVer: "v1.12.4"}

	// Fast GitHub wins immediately.
	var stage string
	github := func(context.Context, string) (*UpdateStatus, error) { return githubNewer, nil }
	intranet := func(ctx context.Context, _, _ string) (*UpdateStatus, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	status, err := checkPreferred(context.Background(), "v1.11.2", "http://127.0.0.1:8090", func(s string) { stage = s }, github, intranet)
	if err != nil || status != githubNewer || stage != "parallel" {
		t.Fatalf("parallel GitHub win = %+v, %v, stage=%q", status, err, stage)
	}

	// Fast stale intranet waits for GitHub and picks newer GitHub version.
	github = func(ctx context.Context, _ string) (*UpdateStatus, error) {
		time.Sleep(40 * time.Millisecond)
		return githubNewer, nil
	}
	intranet = func(context.Context, string, string) (*UpdateStatus, error) { return intranetStale, nil }
	status, err = checkPreferred(context.Background(), "v1.11.2", "http://127.0.0.1:8090", nil, github, intranet)
	if err != nil || status != githubNewer {
		t.Fatalf("expected newer GitHub over fast stale intranet, got = %+v, %v", status, err)
	}

	// Fast intranet wins immediately when GitHub errors.
	github = func(context.Context, string) (*UpdateStatus, error) { return nil, errors.New("github offline") }
	intranet = func(context.Context, string, string) (*UpdateStatus, error) { return intranetStale, nil }
	status, err = checkPreferred(context.Background(), "v1.11.2", "http://127.0.0.1:8090", nil, github, intranet)
	if err != nil || status != intranetStale {
		t.Fatalf("expected intranet fallback when GitHub errors, got = %+v, %v", status, err)
	}

	// Both fail -> surfaces both underlying errors.
	github = func(context.Context, string) (*UpdateStatus, error) { return nil, errors.New("http 403: API rate limit exceeded") }
	intranet = func(context.Context, string, string) (*UpdateStatus, error) { return nil, errors.New("connection refused") }
	_, err = checkPreferred(context.Background(), "v1.11.2", "http://127.0.0.1:8090", nil, github, intranet)
	if err == nil || !strings.Contains(err.Error(), "API rate limit exceeded") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("expected combined error with both causes, got: %v", err)
	}
}

func TestCheckPreferredRespectsDeadline(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	github := func(ctx context.Context, _ string) (*UpdateStatus, error) { <-ctx.Done(); return nil, ctx.Err() }
	intranet := func(ctx context.Context, _, _ string) (*UpdateStatus, error) { <-ctx.Done(); return nil, ctx.Err() }
	start := time.Now()
	_, err := checkPreferred(parent, "v1.11.2", "http://127.0.0.1:8090", nil, github, intranet)
	if err == nil || time.Since(start) > time.Second {
		t.Fatalf("deadline result = %v, duration=%s", err, time.Since(start))
	}
}

func TestFetchJSONContextRetriesTransientFailure(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			t.Errorf("expected User-Agent header")
		}
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"message":"upstream bad gateway"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(ReleaseInfo{TagName: "v1.12.0"})
	}))
	defer srv.Close()

	var release ReleaseInfo
	if err := fetchJSONContext(context.Background(), srv.URL, &release); err != nil {
		t.Fatalf("expected retry to succeed on 3rd attempt, got: %v", err)
	}
	if release.TagName != "v1.12.0" || attempts.Load() != 3 {
		t.Fatalf("got tag=%q attempts=%d", release.TagName, attempts.Load())
	}
}

func TestFetchJSONContextSurfacesGitHubErrorMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded for 1.2.3.4"}`))
	}))
	defer srv.Close()

	var release ReleaseInfo
	err := fetchJSONContext(context.Background(), srv.URL, &release)
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "API rate limit exceeded") {
		t.Fatalf("expected detailed 403 rate limit message, got: %v", err)
	}
}

func TestGitHubCheckKeepsLatestWhenHistoryTimesOut(t *testing.T) {
	var network *httptest.Server
	network = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			_ = json.NewEncoder(w).Encode(ReleaseInfo{TagName: "v1.11.3", Assets: []Asset{{Name: "opscopilot-windows.zip", BrowserDownloadURL: network.URL + "/opscopilot-windows.zip"}}})
		case "/history":
			<-r.Context().Done()
		}
	}))
	defer network.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	status, err := checkGitHub(ctx, "v1.11.2", network.URL+"/latest", network.URL+"/history")
	if err != nil || status == nil || !status.HasUpdate || status.Source != "github" {
		t.Fatalf("latest release lost after history timeout: %+v, %v", status, err)
	}
}
