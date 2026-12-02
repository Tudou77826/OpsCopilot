package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"opscopilot/pkg/servicecenter"
)

const (
	checkBudget          = 15 * time.Second
	githubGraceWithIntra = 5 * time.Second
	preferredAPIAttempts = 3
	preferredRetryBase   = 400 * time.Millisecond
)

// CheckPreferred queries GitHub and the configured intranet service in parallel.
// If GitHub succeeds first it wins immediately; if intranet succeeds first we
// wait briefly (up to githubGraceWithIntra) for GitHub so a stale intranet
// mirror never hides a newer GitHub release, then pick the higher version.
func CheckPreferred(parent context.Context, current, base string, stage func(string)) (*UpdateStatus, error) {
	return checkPreferred(parent, current, base, stage, CheckGitHubContext, CheckIntranetContext)
}

func checkPreferred(parent context.Context, current, base string, stage func(string), github func(context.Context, string) (*UpdateStatus, error), intranet func(context.Context, string, string) (*UpdateStatus, error)) (*UpdateStatus, error) {
	ctx, cancel := context.WithTimeout(parent, checkBudget)
	defer cancel()

	if base == "" {
		if stage != nil {
			stage("github")
		}
		return github(ctx, current)
	}

	if stage != nil {
		stage("parallel")
	}

	type result struct {
		status *UpdateStatus
		err    error
	}
	raceCtx, stopRace := context.WithCancel(ctx)
	defer stopRace()

	ghCh := make(chan result, 1)
	inCh := make(chan result, 1)
	go func() {
		status, err := github(raceCtx, current)
		ghCh <- result{status: status, err: err}
	}()
	go func() {
		status, err := intranet(raceCtx, base, current)
		inCh <- result{status: status, err: err}
	}()

	var ghRes, inRes *result
	var graceTimer *time.Timer
	var graceCh <-chan time.Time
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()

	for ghRes == nil || inRes == nil {
		select {
		case r := <-ghCh:
			ghRes = &r
			if r.err == nil && r.status != nil {
				if inRes != nil && inRes.err == nil && inRes.status != nil {
					stopRace()
					return pickNewerStatus(r.status, inRes.status), nil
				}
				// GitHub succeeded first: return immediately as primary source.
				stopRace()
				return r.status, nil
			}
			// GitHub failed; if intranet already succeeded, return intranet immediately.
			if inRes != nil && inRes.err == nil && inRes.status != nil {
				stopRace()
				return inRes.status, nil
			}
		case r := <-inCh:
			inRes = &r
			if r.err == nil && r.status != nil {
				if ghRes != nil {
					if ghRes.err == nil && ghRes.status != nil {
						stopRace()
						return pickNewerStatus(ghRes.status, r.status), nil
					}
					stopRace()
					return r.status, nil
				}
				// Intranet succeeded first: give GitHub a short grace window so a
				// stale intranet mirror does not hide a newer GitHub release.
				graceTimer = time.NewTimer(githubGraceWithIntra)
				graceCh = graceTimer.C
			}
		case <-graceCh:
			// GitHub didn't finish within grace window; use already-ready intranet result.
			stopRace()
			return inRes.status, nil
		}
	}

	return nil, fmt.Errorf("GitHub 与内网服务均无法完成检查：GitHub: %v；内网: %w", ghRes.err, inRes.err)
}

// pickNewerStatus returns whichever status advertises a higher version,
// preferring GitHub on equal versions.
func pickNewerStatus(gh, intra *UpdateStatus) *UpdateStatus {
	ghVer := strings.TrimPrefix(gh.LatestVer, "v")
	inVer := strings.TrimPrefix(intra.LatestVer, "v")
	if compareVersions(inVer, ghVer) > 0 {
		return intra
	}
	return gh
}

func CheckGitHubContext(ctx context.Context, current string) (*UpdateStatus, error) {
	return checkGitHub(ctx, current, latestReleaseURL, allReleasesURL)
}

func checkGitHub(ctx context.Context, current, latestURL, historyURL string) (*UpdateStatus, error) {
	var release ReleaseInfo
	if err := fetchJSONContext(ctx, latestURL, &release); err != nil {
		return nil, err
	}
	if !servicecenter.ValidVersion(release.TagName) {
		return nil, fmt.Errorf("GitHub 版本信息无效")
	}
	downloadURL := selectDownloadURL(release.Assets)
	if downloadURL == "" {
		return nil, fmt.Errorf("GitHub 版本缺少 Windows 安装包")
	}
	hasUpdate := compareVersions(strings.TrimPrefix(current, "v"), strings.TrimPrefix(release.TagName, "v")) < 0
	status := &UpdateStatus{CurrentVer: current, LatestVer: release.TagName, Source: "github", Release: &release, HasUpdate: hasUpdate, DownloadURL: downloadURL}
	if hasUpdate {
		var history []ReleaseInfo
		if err := fetchJSONContext(ctx, historyURL, &history); err == nil {
			status.SkippedVersions, status.Release.Body = cumulativeChangelog(strings.TrimPrefix(current, "v"), &release, history)
		}
	}
	return status, nil
}

// FetchPreferredHistory queries GitHub and the configured intranet service in
// parallel, giving GitHub a brief grace window if intranet responds first so
// newer release notes on GitHub are not hidden by a stale mirror.
func FetchPreferredHistory(parent context.Context, base string) ([]ReleaseInfo, error) {
	ctx, cancel := context.WithTimeout(parent, checkBudget)
	defer cancel()

	fetchGH := func(c context.Context) ([]ReleaseInfo, error) {
		var releases []ReleaseInfo
		if err := fetchJSONContext(c, allReleasesURL, &releases); err != nil {
			return nil, err
		}
		if len(releases) > 20 {
			releases = releases[:20]
		}
		return releases, nil
	}

	if base == "" {
		return fetchGH(ctx)
	}

	type histResult struct {
		releases []ReleaseInfo
		err      error
	}
	raceCtx, stopRace := context.WithCancel(ctx)
	defer stopRace()

	ghCh := make(chan histResult, 1)
	inCh := make(chan histResult, 1)
	go func() {
		rel, err := fetchGH(raceCtx)
		ghCh <- histResult{releases: rel, err: err}
	}()
	go func() {
		rel, err := IntranetHistoryContext(raceCtx, base)
		inCh <- histResult{releases: rel, err: err}
	}()

	var ghRes, inRes *histResult
	var graceTimer *time.Timer
	var graceCh <-chan time.Time
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()

	for ghRes == nil || inRes == nil {
		select {
		case r := <-ghCh:
			ghRes = &r
			if r.err == nil {
				stopRace()
				return r.releases, nil
			}
			if inRes != nil && inRes.err == nil {
				stopRace()
				return inRes.releases, nil
			}
		case r := <-inCh:
			inRes = &r
			if r.err == nil {
				if ghRes != nil {
					if ghRes.err == nil {
						stopRace()
						return ghRes.releases, nil
					}
					stopRace()
					return r.releases, nil
				}
				graceTimer = time.NewTimer(githubGraceWithIntra)
				graceCh = graceTimer.C
			}
		case <-graceCh:
			stopRace()
			return inRes.releases, nil
		}
	}
	return nil, fmt.Errorf("GitHub 与内网服务均无法加载版本日志：GitHub: %v；内网: %w", ghRes.err, inRes.err)
}

func fetchJSONContext(ctx context.Context, endpoint string, out any) error {
	client := newHTTPClient(0)
	defer client.CloseIdleConnections()

	var lastErr error
	for attempt := 1; attempt <= preferredAPIAttempts; attempt++ {
		if ctx.Err() != nil {
			if lastErr != nil {
				return lastErr
			}
			return ctx.Err()
		}
		err := fetchJSONAttempt(ctx, client, endpoint, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isRetryableErr(err) || attempt == preferredAPIAttempts || ctx.Err() != nil {
			break
		}
		wait := preferredRetryBase << (attempt - 1)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return lastErr
		case <-timer.C:
		}
	}
	if preferredAPIAttempts > 1 && isRetryableErr(lastErr) {
		return fmt.Errorf("%v（已重试 %d 次）", lastErr, preferredAPIAttempts)
	}
	return lastErr
}

func fetchJSONAttempt(ctx context.Context, client *http.Client, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return &fatalError{err: err}
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "OpsCopilot-Updater")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bodySnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		detail := extractAPIErrorDetail(bodySnippet, resp.Header)
		if detail != "" {
			return &httpStatusError{Code: resp.StatusCode, Body: detail}
		}
		return &httpStatusError{Code: resp.StatusCode, Body: http.StatusText(resp.StatusCode)}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out); err != nil {
		return &fatalError{err: fmt.Errorf("解析更新响应失败: %w", err)}
	}
	return nil
}

func extractAPIErrorDetail(body []byte, header http.Header) string {
	var parsed struct {
		Message string `json:"message"`
	}
	msg := ""
	if json.Unmarshal(body, &parsed) == nil && strings.TrimSpace(parsed.Message) != "" {
		msg = strings.TrimSpace(parsed.Message)
	} else {
		msg = strings.TrimSpace(string(body))
		if len(msg) > 160 {
			msg = msg[:160] + "..."
		}
	}
	if header != nil && header.Get("X-RateLimit-Remaining") == "0" {
		if msg != "" {
			return msg + " (rate limit remaining=0)"
		}
		return "rate limit remaining=0"
	}
	return msg
}

// isContextCanceled reports whether err is a deliberate context cancellation.
func isContextCanceled(err error) bool {
	return errors.Is(err, context.Canceled)
}
