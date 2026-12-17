// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package web

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ElcanoTek/lens/internal/auth"
	"github.com/ElcanoTek/lens/internal/config"
	"github.com/ElcanoTek/lens/internal/jobs"
)

// dashboardActions are every state-changing dashboard POST route with a
// form that would succeed when the request is genuine.
func dashboardActions(h *harness) map[string]url.Values {
	h.writeInput("a.csv", "Domain\na.com\n")
	h.writeInput("b.csv", "Domain\nb.com\n")
	h.writeInput("c.csv", "Domain\nc.com\n")
	h.writeInput("d.csv", "Domain\nd.com\n")
	return map[string]url.Values{
		"/jobs":                 {"input_file": {"a.csv"}},
		"/files/rename":         {"destination": {"inputs"}, "filename": {"b.csv"}, "new_name": {"renamed.csv"}},
		"/files/delete":         {"destination": {"inputs"}, "filename": {"c.csv"}},
		"/files/batch-delete":   {"destination": {"inputs"}, "filenames": {"d.csv"}},
		"/files/batch-download": {"destination": {"inputs"}, "filenames": {"a.csv"}},
		"/jobs/x/pause":         {},
		"/jobs/x/resume":        {},
		"/jobs/x/prioritize":    {},
		"/jobs/x/cancel":        {},
		"/jobs/x/delete":        {},
	}
}

// postRaw sends a form without the harness adding the CSRF token.
func (h *harness) postRaw(path string, values url.Values, headers ...string) (reply, string) {
	h.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, h.ts.URL+path, strings.NewReader(values.Encode()))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	return roundTrip(h.t, h.client, req)
}

func withToken(values url.Values, token string) url.Values {
	out := url.Values{}
	for k, v := range values {
		out[k] = append([]string(nil), v...)
	}
	out.Set("csrf_token", token)
	return out
}

// A signed-in browser's POST is refused unless it carries the session's
// CSRF token, so a page on another site (or a sibling subdomain that shares
// the SameSite=Lax cookie) cannot drive the dashboard.
func TestDashboardPostsRequireTheSessionCSRFToken(t *testing.T) {
	h := newHarness(t, false)
	for path, form := range dashboardActions(h) {
		for name, values := range map[string]url.Values{
			"missing": form,
			"wrong":   withToken(form, strings.Repeat("0", 64)),
		} {
			if resp, body := h.postRaw(path, values); resp.StatusCode != http.StatusForbidden || body != `{"detail":"Forbidden"}` {
				t.Errorf("%s with %s token: %d %s", path, name, resp.StatusCode, body)
			}
		}
	}
	if len(h.jobs()) != 0 {
		t.Fatal("a job was queued without a CSRF token")
	}
	for _, name := range []string{"b.csv", "c.csv", "d.csv"} {
		if !exists(filepath.Join(h.dirs.Inputs, name)) {
			t.Fatalf("%s was changed without a CSRF token", name)
		}
	}
	// The page's own token works.
	if resp := h.postForm("/jobs", url.Values{"input_file": {"a.csv"}}); resp.StatusCode != http.StatusSeeOther || location(resp) != "/?message=Job+queued" {
		t.Fatal(resp.StatusCode, location(resp))
	}
}

// Another user's (or an expired session's) token is not this session's.
func TestCSRFTokenIsBoundToTheSession(t *testing.T) {
	h := newHarness(t, false)
	h.writeInput("a.csv", "Domain\na.com\n")
	other := auth.ElcanoCSRFToken(h.auth.cookie("someone-else@elcanotek.com"))
	if resp, _ := h.postRaw("/jobs", url.Values{"input_file": {"a.csv"}, "csrf_token": {other}}); resp.StatusCode != http.StatusForbidden {
		t.Fatal(resp.StatusCode)
	}
}

// Even with a valid token, a browser that says the request came from
// another origin (a cross-site page, or a sibling subdomain that is
// "same-site") is refused.
func TestDashboardPostsRejectCrossOriginRequests(t *testing.T) {
	h := newHarness(t, false)
	for path, form := range dashboardActions(h) {
		values := withToken(form, h.csrf())
		for _, headers := range [][]string{
			{"Sec-Fetch-Site", "cross-site"},
			{"Sec-Fetch-Site", "same-site"},
			{"Origin", "https://evil.example"},
			{"Origin", "https://sibling." + strings.TrimPrefix(h.ts.URL, "http://")},
		} {
			if resp, _ := h.postRaw(path, values, headers...); resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s with %v: %d", path, headers, resp.StatusCode)
			}
		}
	}
	if len(h.jobs()) != 0 {
		t.Fatal("a cross-origin request queued a job")
	}
	// The browser's own same-origin form post goes through.
	resp, _ := h.postRaw("/jobs", withToken(url.Values{"input_file": {"a.csv"}}, h.csrf()), "Origin", h.ts.URL, "Sec-Fetch-Site", "same-origin")
	if resp.StatusCode != http.StatusSeeOther || location(resp) != "/?message=Job+queued" {
		t.Fatal(resp.StatusCode, location(resp))
	}
	// Sign-out is guarded the same way.
	if resp, _ := h.postRaw("/logout", url.Values{}, "Sec-Fetch-Site", "cross-site"); resp.StatusCode != http.StatusForbidden {
		t.Fatal("cross-site logout:", resp.StatusCode)
	}
}

// The upload form streams its files, so its token must come first: nothing
// is read or stored for a request that has not proved it came from the page.
func TestUploadRequiresTheCSRFTokenBeforeAnyFile(t *testing.T) {
	h := newHarness(t, false)
	build := func(fields ...[2]string) (*bytes.Buffer, string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for _, f := range fields {
			if f[0] == "file" {
				pw, _ := mw.CreateFormFile("file", "list.csv")
				_, _ = pw.Write([]byte(f[1]))
				continue
			}
			_ = mw.WriteField(f[0], f[1])
		}
		_ = mw.Close()
		return &buf, mw.FormDataContentType()
	}
	for name, fields := range map[string][][2]string{
		"missing":     {{"destination", "inputs"}, {"file", "Domain\na.com\n"}},
		"wrong":       {{"csrf_token", "nope"}, {"destination", "inputs"}, {"file", "Domain\na.com\n"}},
		"after files": {{"destination", "inputs"}, {"file", "Domain\na.com\n"}, {"csrf_token", h.csrf()}},
	} {
		body, ctype := build(fields...)
		if resp, _ := h.send(http.MethodPost, "/files/upload", body, ctype); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
		if exists(filepath.Join(h.dirs.Inputs, "list.csv")) {
			t.Fatalf("%s: the file was stored", name)
		}
	}
	body, ctype := build([2]string{"csrf_token", h.csrf()}, [2]string{"destination", "inputs"}, [2]string{"file", "Domain\na.com\n"})
	if resp, _ := h.send(http.MethodPost, "/files/upload", body, ctype); resp.StatusCode != http.StatusSeeOther || !exists(filepath.Join(h.dirs.Inputs, "list.csv")) {
		t.Fatal(resp.StatusCode, location(resp))
	}
}

// Every POST form the page renders carries the token (first, so the upload
// form's streaming reader meets it before any file), and the page exposes it
// to main.js for the forms it builds.
func TestEveryDashboardFormCarriesTheCSRFToken(t *testing.T) {
	h := newHarness(t, false)
	h.writeInput("a.csv", "Domain\na.com\n")
	h.postForm("/jobs", url.Values{"input_file": {"a.csv"}})
	h.writeOutput(h.jobs()[0].ID+"_output.csv", "Domain\n")
	_, page := h.get("/")
	token := h.csrf()
	if !strings.Contains(page, `<meta name="csrf-token" content="`+token+`">`) {
		t.Fatal("the page does not expose the CSRF token")
	}
	forms := regexp.MustCompile(`(?s)<form method="post"[^>]*>(.*?)</form>`).FindAllStringSubmatch(page, -1)
	if len(forms) < 7 {
		t.Fatalf("only %d POST forms on the page", len(forms))
	}
	hidden := `<input type="hidden" name="csrf_token" value="` + token + `">`
	for _, form := range forms {
		if !strings.HasPrefix(strings.TrimSpace(form[1]), hidden) {
			t.Errorf("form does not start with the CSRF token:\n%s", form[0])
		}
	}
	js, err := os.ReadFile("../../static/main.js")
	if err != nil {
		t.Fatal(err)
	}
	built := regexp.MustCompile("`<form method=\"post\"[^`]*`").FindAllString(string(js), -1)
	if len(built) == 0 {
		t.Fatal("main.js builds no forms")
	}
	for _, form := range built {
		if !strings.Contains(form, "${csrfField}") {
			t.Errorf("main.js builds a form without the CSRF field: %s", form)
		}
	}
}

// Central mode binds the token to the Lens session the same way.
func TestCentralModeDashboardPostsRequireTheSessionCSRFToken(t *testing.T) {
	store, err := auth.OpenStore(context.Background(), filepath.Join(t.TempDir(), "access.db"), 3600, 86400)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	client, err := auth.NewClient("http://auth.example.com", "http://lens.example.com", "lens", "a-test-secret-that-is-at-least-32-bytes", true)
	if err != nil {
		t.Fatal(err)
	}
	central := auth.NewCentralProvider(store, client, nil, []byte("test-session-secret-with-at-least-32-bytes"), false)
	if err := store.GrantAccess(context.Background(), "tester@elcanotek.com"); err != nil {
		t.Fatal(err)
	}
	session, err := store.CreateSession(context.Background(), "sub-1", "tester@elcanotek.com")
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, false, func(o *Options) { o.Auth = NewAuthProvider(central) })
	u, _ := url.Parse(h.ts.URL)
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(u, []*http.Cookie{{Name: central.CookieName, Value: session}})
	h.client.Jar = jar
	h.writeInput("a.csv", "Domain\na.com\n")

	if resp, _ := h.postRaw("/jobs", url.Values{"input_file": {"a.csv"}}); resp.StatusCode != http.StatusForbidden {
		t.Fatal("no token:", resp.StatusCode)
	}
	token := auth.CSRFTokenForSession(session)
	if resp, _ := h.postRaw("/jobs", url.Values{"input_file": {"a.csv"}, "csrf_token": {token}}, "Sec-Fetch-Site", "same-site"); resp.StatusCode != http.StatusForbidden {
		t.Fatal("same-site:", resp.StatusCode)
	}
	if resp, _ := h.postRaw("/jobs", url.Values{"input_file": {"a.csv"}, "csrf_token": {token}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatal("with token:", resp.StatusCode, location(resp))
	}
	_, page := h.get("/")
	if !strings.Contains(page, `<meta name="csrf-token" content="`+token+`">`) {
		t.Fatal("central page lacks the token")
	}
}

// config.json's research_fallback_enabled is the master switch: a dashboard
// job on a Lens that turned research off is recorded (and shown) with it off,
// and the checkbox is not offered.
func TestDashboardJobsFollowTheResearchFallbackSwitch(t *testing.T) {
	cfg := config.Default()
	cfg.ResearchFallbackEnabled = false
	h := newHarness(t, false, func(o *Options) { o.Config = cfg })
	h.writeInput("a.csv", "Domain\na.com\n")
	if resp := h.postForm("/jobs", url.Values{"input_file": {"a.csv"}, "research_fallback": {"off", "on"}}); location(resp) != "/?message=Job+queued" {
		t.Fatal(location(resp))
	}
	if job := h.jobs()[0]; job.ResearchFallback {
		t.Fatal("the job records research fallback the run will not do")
	}
	if args := strings.Join(h.srv.Manager().Command(&h.jobs()[0]), " "); !strings.Contains(args, "--research-fallback off") {
		t.Fatal(args)
	}
	_, page := h.get("/")
	if !regexp.MustCompile(`<input type="checkbox" id="research-fallback-check" name="research_fallback" value="on" disabled>`).MatchString(page) {
		t.Fatal("the research checkbox is still offered")
	}
}

// config.json's deep_retry_enabled is the master switch too, as the API
// already enforces it: on a Lens that turned the headless-Chrome retry off,
// a dashboard or `lens submit` job is recorded (and run) with it off and the
// checkbox is not offered. Where it is on, it is the default.
func TestDashboardJobsFollowTheDeepRetrySwitch(t *testing.T) {
	off := config.Default()
	off.DeepRetryEnabled = false
	h := newHarness(t, false, func(o *Options) { o.Config = off })
	h.writeInput("a.csv", "Domain\na.com\n")
	if resp := h.postForm("/jobs", url.Values{"input_file": {"a.csv"}, "deep_retry": {"off", "on"}}); location(resp) != "/?message=Job+queued" {
		t.Fatal(location(resp))
	}
	entry := h.spoolEntry("submit-deep", []byte("Domain\nexample.com\n"), map[string]any{"deep_retry": true})
	h.srv.ProcessSpoolOnce()
	if id, _ := spoolResult(t, entry)["job_id"].(string); id == "" {
		t.Fatal("spooled job not created")
	}
	for _, job := range h.jobs() {
		if job.DeepRetry {
			t.Fatalf("job %s records a deep retry the switch turned off", job.ID)
		}
		if args := strings.Join(h.srv.Manager().Command(&job), " "); !strings.Contains(args, "--deep-retry off") {
			t.Fatal(args)
		}
	}
	// Deep scrape mode is headless Chrome for every site: the same switch
	// keeps it off.
	if resp := h.postForm("/jobs", url.Values{"input_file": {"a.csv"}, "mode": {"deep"}}); !strings.Contains(location(resp), "error=") {
		t.Fatal("deep mode queued:", location(resp))
	}
	deepMode := h.spoolEntry("submit-deep-mode", []byte("Domain\nexample.com\n"), map[string]any{"mode": "deep"})
	h.srv.ProcessSpoolOnce()
	if msg, _ := spoolResult(t, deepMode)["error"].(string); msg == "" {
		t.Fatal("spooled deep-mode job was queued")
	}
	if n := len(h.jobs()); n != 2 {
		t.Fatalf("%d jobs, want the two non-deep ones", n)
	}
	_, page := h.get("/")
	if !regexp.MustCompile(`<input type="checkbox" id="deep-retry-check" name="deep_retry" value="on" disabled>`).MatchString(page) {
		t.Fatal("the deep retry checkbox is still offered")
	}

	on := config.Default()
	on.DeepRetryEnabled = true
	h = newHarness(t, false, func(o *Options) { o.Config = on })
	h.writeInput("a.csv", "Domain\na.com\n")
	h.postForm("/jobs", url.Values{"input_file": {"a.csv"}, "deep_retry": {"off", "on"}})
	h.postForm("/jobs", url.Values{"input_file": {"a.csv"}, "deep_retry": {"off"}})
	h.postForm("/jobs", url.Values{"input_file": {"a.csv"}})
	h.postForm("/jobs", url.Values{"input_file": {"a.csv"}, "mode": {"deep"}})
	list := h.oldestFirst()
	if len(list) != 4 || !list[0].DeepRetry || list[1].DeepRetry || !list[2].DeepRetry || list[3].Mode != "deep" {
		t.Fatalf("checked, unchecked, left out, deep mode: %+v", list)
	}
	_, page = h.get("/")
	if !regexp.MustCompile(`<input type="checkbox" id="deep-retry-check" name="deep_retry" value="on" checked>`).MatchString(page) {
		t.Fatal("the deep retry checkbox is not on by default where config.json turns it on")
	}
}

// A deep-mode job already in the queue (queued before config.json turned
// deep retry off, or by an older release) fails when it would start
// instead of launching Chrome.
func TestQueuedDeepModeJobIsRefusedWhenItStarts(t *testing.T) {
	off := config.Default()
	off.DeepRetryEnabled = false
	h := newHarness(t, true, func(o *Options) {
		o.Config = off
		m := jobs.NewManager(o.Home)
		m.Executable = fakeExecutable(t, o.Home, `touch "$(dirname "$0")/ran"; exit 0`)
		m.BaseArgs = nil
		o.Manager = m
	})
	job, err := h.srv.Manager().Create(jobs.NewJob{InputFile: "a.csv", Mode: "deep"})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h, job.ID, jobs.StatusFailed)
	if got, _ := h.srv.Manager().Get(job.ID); got.Error != errDeepModeOff.Error() || exists(filepath.Join(h.srv.home, "ran")) {
		t.Fatalf("job = %+v", got)
	}
}
