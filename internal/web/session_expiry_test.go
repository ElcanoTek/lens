// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package web

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	lens "github.com/ElcanoTek/lens"
)

func TestSessionExpiryMarkupAndLoginLinks(t *testing.T) {
	h := newHarness(t, false)
	for _, tc := range []struct {
		lang, dir, title, signIn, stay string
	}{
		{"en", "ltr", "Your session has expired", "Sign in again", "Stay on page"},
		{"es", "ltr", "Tu sesión ha caducado", "Volver a iniciar sesión", "Permanecer en la página"},
		{"ar", "rtl", "انتهت صلاحية جلستك", "تسجيل الدخول مجدداً", "البقاء في الصفحة"},
	} {
		resp, body := h.get("/?lang=" + tc.lang)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", tc.lang, resp.StatusCode)
		}
		for _, want := range []string{
			`<html lang="` + tc.lang + `" dir="` + tc.dir + `">`,
			`id="session-expired-banner" class="alert alert--warning has-icon session-expired-banner" role="alert" hidden`,
			`#alert-triangle`,
			`<dialog class="modal modal--sm" id="session-expired-modal" aria-labelledby="session-expired-title" aria-describedby="session-expired-text">`,
			`id="session-expired-dismiss"`,
			`id="session-expired-signin"`,
			`href="/auth/login?next=%2F&amp;lang=` + tc.lang + `"`,
			tc.title,
			tc.signIn,
			tc.stay,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q in rendered index", tc.lang, want)
			}
		}
	}
}

func TestSessionExpiryRuntimeBehavior(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is an optional developer tool for browser-runtime tests")
	}
	raw, err := fs.ReadFile(lens.Static, "static/main.js")
	if err != nil {
		t.Fatal(err)
	}
	script := `
const vm = require('node:vm');
const assert = require('node:assert/strict');
const source = JSON.parse(process.argv[1]);

function makeElement(id, extra = {}) {
  const listeners = {};
  const attrs = {};
  const el = {
    id,
    hidden: false,
    open: false,
    disabled: false,
    value: '',
    textContent: '',
    innerHTML: '',
    className: '',
    dataset: {},
    style: {},
    focused: 0,
    showModalCalls: 0,
    closeCalls: 0,
    classList: {
      toggle() {},
      add() {},
      remove() {},
    },
    addEventListener(type, fn) {
      (listeners[type] ||= []).push(fn);
    },
    dispatch(type, event = {}) {
      for (const fn of listeners[type] || []) fn(event);
    },
    setAttribute(k, v) {
      attrs[k] = String(v);
      if (k === 'href') el.href = String(v);
    },
    getAttribute(k) {
      return Object.prototype.hasOwnProperty.call(attrs, k) ? attrs[k] : null;
    },
    focus() {
      el.focused += 1;
    },
    showModal() {
      if (el.open) throw new Error('InvalidStateError: dialog already open');
      el.open = true;
      el.showModalCalls += 1;
    },
    close() {
      if (!el.open) return;
      el.open = false;
      el.closeCalls += 1;
      el.dispatch('close');
    },
    querySelector() { return null; },
    querySelectorAll() { return []; },
    ...extra,
  };
  return el;
}

function flush() {
  return new Promise((resolve) => setImmediate(resolve));
}

function boot({ url = 'https://lens.example/', lang = 'en', fetchImpl }) {
  const bannerLink = makeElement('banner-signin', { href: '/auth/login?next=%2F&lang=' + lang });
  const banner = makeElement('session-expired-banner', {
    hidden: true,
    querySelector: (sel) => (sel === '.session-expired-signin' ? bannerLink : null),
  });
  const modal = makeElement('session-expired-modal');
  const modalSignin = makeElement('session-expired-signin', { href: '/auth/login?next=%2F&lang=' + lang });
  const modalDismiss = makeElement('session-expired-dismiss');
  const monitorModal = makeElement('monitor-modal');
  const monitorClose = makeElement('monitor-modal-close');
  const monitorJobId = makeElement('monitor-job-id');
  const monitorJobInput = makeElement('monitor-job-input');
  const monitorJobTiming = makeElement('monitor-job-timing');
  const monitorJobStatus = makeElement('monitor-job-status');
  const liveProgressSummary = makeElement('live-progress-summary');
  const liveLog = makeElement('live-log');
  const viewBtn = makeElement('view-btn', { dataset: { jobId: 'job-1', jobName: 'Run 1' } });
  const activeRow = makeElement('row-1', { dataset: { jobId: 'job-1', status: 'running' } });

  const byId = {
    'session-expired-banner': banner,
    'session-expired-modal': modal,
    'session-expired-signin': modalSignin,
    'session-expired-dismiss': modalDismiss,
    'monitor-modal': monitorModal,
    'monitor-modal-close': monitorClose,
    'monitor-job-id': monitorJobId,
    'monitor-job-input': monitorJobInput,
    'monitor-job-timing': monitorJobTiming,
    'monitor-job-status': monitorJobStatus,
    'live-progress-summary': liveProgressSummary,
    'live-log': liveLog,
  };

  let docReady = null;
  let intervalFn = null;
  let intervalId = 0;
  let clearedIntervals = [];
  const fetchCalls = [];
  const parsedUrl = new URL(url);

  const context = {
    URL,
    URLSearchParams,
    Intl,
    CSS: { escape: (s) => String(s) },
    fetch: (input, init) => {
      fetchCalls.push(String(input));
      return fetchImpl(String(input), init);
    },
    setInterval: (fn) => {
      intervalFn = fn;
      intervalId += 1;
      return intervalId;
    },
    clearInterval: (id) => {
      clearedIntervals.push(id);
      intervalFn = null;
    },
    setTimeout: () => 0,
    window: {
      location: {
        href: parsedUrl.href,
        pathname: parsedUrl.pathname,
        search: parsedUrl.search,
      },
      history: { replaceState() {} },
      localStorage: { getItem() { return null; }, setItem() {} },
      LensI18n: {
        language: lang,
        locale: lang === 'es' ? 'es-ES' : 'en-US',
        text: (s, ...vals) => s.replace(/\{(\d+)\}/g, (_, i) => vals[i] ?? ''),
        html: (s, ...vals) => s.replace(/\{(\d+)\}/g, (_, i) => vals[i] ?? ''),
        number: (n) => String(n),
      },
    },
    document: {
      getElementById: (id) => byId[id] || null,
      querySelector: (sel) => {
        if (sel.includes('.panel-runs tbody tr[data-status="queued"]')) return activeRow;
        if (sel.includes('.panel-runs tbody tr[data-job-id=')) return activeRow;
        return null;
      },
      querySelectorAll: (sel) => {
        if (sel === '.session-expired-signin') return [bannerLink, modalSignin];
        if (sel === '.js-view-job') return [viewBtn];
        return [];
      },
      addEventListener: (type, fn) => {
        if (type === 'DOMContentLoaded') docReady = fn;
      },
    },
  };

  vm.runInNewContext(source, context);
  assert.ok(docReady, 'DOMContentLoaded handler registered');
  docReady();

  return {
    banner,
    bannerLink,
    modal,
    modalSignin,
    modalDismiss,
    monitorModal,
    monitorJobTiming,
    liveProgressSummary,
    liveLog,
    viewBtn,
    fetchCalls,
    clearedIntervals,
    tick: () => { if (intervalFn) intervalFn(); },
    hasInterval: () => intervalFn !== null,
  };
}

(async () => {
  // 1. Queue poll 401 stops polling, opens modal, shows banner, preserves path + lang.
  {
    const env = boot({
      url: 'https://lens.example/dashboard?filter=active',
      lang: 'es',
      fetchImpl: async () => ({ status: 401, ok: false, json: async () => ({ detail: 'Unauthorized' }) }),
    });
    await flush();
    await flush();
    assert.equal(env.fetchCalls.length, 1);
    assert.equal(env.fetchCalls[0], '/api/jobs/queue');
    assert.equal(env.banner.hidden, false);
    assert.equal(env.modal.open, true);
    assert.equal(env.modal.showModalCalls, 1);
    assert.equal(env.modalSignin.focused, 1);
    assert.equal(env.clearedIntervals.length, 1);
    assert.equal(env.hasInterval(), false);
    const expectedLogin = '/auth/login?next=%2Fdashboard%3Ffilter%3Dactive&lang=es';
    assert.equal(env.modalSignin.href, expectedLogin);
    assert.equal(env.bannerLink.href, expectedLogin);

    // Dismissing modal ("Stay on page") keeps banner visible and focuses banner sign-in link.
    env.modalDismiss.dispatch('click');
    assert.equal(env.modal.open, false);
    assert.equal(env.banner.hidden, false);
    assert.equal(env.bannerLink.focused, 1);

    // Clicking "Watch live" after expiry re-opens modal without fetching.
    env.viewBtn.dispatch('click');
    await flush();
    assert.equal(env.modal.open, true);
    assert.equal(env.fetchCalls.length, 1);
  }

  // 2. Live monitor 401 is non-destructive (preserves existing log + timing) and idempotent across concurrent 401s.
  {
    let mode = 'ok';
    const env = boot({
      fetchImpl: async (url) => {
        if (mode === 'ok' && url.startsWith('/api/jobs/live')) {
          return {
            status: 200,
            ok: true,
            json: async () => ({
              job: { id: 'job-1', name: 'Run 1', status: 'running', input_file: 'sites.csv', started_at: new Date().toISOString() },
              progress: { total_domains: 10, processed: 4, successful: 4, errors: 0, retrying: 0 },
              log_lines: ['line 1', 'line 2'],
            }),
          };
        }
        if (mode === 'ok') {
          return { status: 200, ok: true, json: async () => ({ jobs: [] }) };
        }
        return { status: 401, ok: false, json: async () => ({ detail: 'Unauthorized' }) };
      },
    });
    await flush();
    env.viewBtn.dispatch('click');
    await flush();
    await flush();
    assert.equal(env.liveLog.textContent, 'line 1\nline 2');
    const timingBefore = env.monitorJobTiming.textContent;
    assert.ok(!timingBefore.includes('unavailable'));

    // Both /api/jobs/live and /api/jobs/queue return 401 on the same tick.
    mode = 'expired';
    env.tick();
    await flush();
    await flush();
    assert.equal(env.modal.open, true);
    assert.equal(env.modal.showModalCalls, 1, 'concurrent 401s must open modal only once');
    assert.equal(env.banner.hidden, false);
    assert.equal(env.clearedIntervals.length, 1);
    assert.equal(env.liveLog.textContent, 'line 1\nline 2', 'existing log output must not be cleared');
    assert.equal(env.monitorJobTiming.textContent, timingBefore, 'existing timing must not be overwritten with unavailable');
  }

  // 3. 5xx, 403, 404, and network errors NEVER trigger session expiry or stop polling.
  for (const scenario of [403, 404, 500, 502, 503, 'network']) {
    const env = boot({
      fetchImpl: async () => {
        if (scenario === 'network') throw new Error('offline');
        return { status: scenario, ok: false, json: async () => ({ detail: 'err' }) };
      },
    });
    await flush();
    env.viewBtn.dispatch('click');
    await flush();
    env.tick();
    await flush();
    assert.equal(env.modal.open, false, 'scenario ' + scenario + ' must not open session-expired modal');
    assert.equal(env.banner.hidden, true, 'scenario ' + scenario + ' must not show session-expired banner');
    assert.equal(env.clearedIntervals.length, 0, 'scenario ' + scenario + ' must not stop polling');
    assert.equal(env.hasInterval(), true, 'scenario ' + scenario + ' keeps interval running');
  }
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	encoded, _ := json.Marshal(string(raw))
	output, err := exec.Command(node, "-e", script, string(encoded)).CombinedOutput()
	if err != nil {
		t.Fatalf("session expiry runtime: %v\n%s", err, output)
	}
}
