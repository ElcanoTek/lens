// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.
document.addEventListener("DOMContentLoaded", () => {
  const { text: T, html: H, number: N, locale, language } = window.LensI18n;
  const nativeInput = document.getElementById("input-file-native");
  const fileDropzone = document.getElementById("fileDropzone");
  const dropzoneStatus = document.getElementById("dropzone-status");
  const fileError = document.getElementById("fileError");
  const inputUploadForm = document.getElementById("input-upload-form");
  const queueJobForm = document.getElementById("queue-job-form");
  const queueJobBtn = document.getElementById("queue-job-btn");
  const deleteInputForm = document.getElementById("delete-input-form");
  const deleteInputFilename = document.getElementById("delete-input-filename");
  const monitorModal = document.getElementById("monitor-modal");
  const monitorModalClose = document.getElementById("monitor-modal-close");
  const monitorJobId = document.getElementById("monitor-job-id");
  const monitorJobInput = document.getElementById("monitor-job-input");
  const monitorJobTiming = document.getElementById("monitor-job-timing");
  const monitorJobStatus = document.getElementById("monitor-job-status");
  const liveProgressSummary = document.getElementById("live-progress-summary");
  const liveLog = document.getElementById("live-log");
  const confirmModal = document.getElementById("confirm-delete-modal");
  const confirmModalTitle = document.getElementById("confirm-modal-title");
  const confirmModalText = document.getElementById("confirm-delete-text");
  const confirmModalAction = document.getElementById("confirm-modal-action");
  const confirmModalCancel = document.getElementById("confirm-modal-cancel");
  const toastRoot = document.getElementById("toast-root");
  const sessionExpiredBanner = document.getElementById("session-expired-banner");
  const sessionExpiredModal = document.getElementById("session-expired-modal");
  const sessionExpiredSignin = document.getElementById("session-expired-signin");
  const sessionExpiredDismiss = document.getElementById("session-expired-dismiss");
  const flashData = document.getElementById("flash-data");
  // Every POST form carries the session's CSRF token, first (the server
  // refuses a dashboard POST without it); rows rebuilt here get it too.
  const csrfMeta = document.querySelector('meta[name="csrf-token"]');
  const csrfField = `<input type="hidden" name="csrf_token" value="${escapeHtml(csrfMeta ? csrfMeta.content : "")}">`;

// Progress-bar segments carry their width as data-pct and get it applied
// here through the CSSOM. Inline style attributes would need CSP
// style-src 'unsafe-inline'; element.style assignments do not.
function applySegmentWidths(root) {
  const scope = root || document;
  scope.querySelectorAll("[data-pct]").forEach((el) => {
    const pct = Number.parseFloat(el.dataset.pct);
    if (Number.isFinite(pct)) el.style.width = `${Math.max(0, Math.min(100, pct))}%`;
  });
}
// This handler is already running because DOMContentLoaded fired. A second
// listener registered from inside it never runs, so the file-mix bars and the
// run status bars stayed at width 0.
applySegmentWidths(document);

  let activeMonitorJobId = null;
  let queuePollInFlight = false;
  let sessionExpired = false;
  let pollTimer = null;

  function stopPolling() {
    if (pollTimer !== null) {
      clearInterval(pollTimer);
      pollTimer = null;
    }
  }

  function buildSessionLoginUrl() {
    const rawTarget = `${window.location.pathname || "/"}${window.location.search || ""}`;
    const next =
      rawTarget.startsWith("/") && !rawTarget.startsWith("//") && rawTarget.length <= 2048
        ? rawTarget
        : "/";
    const params = new URLSearchParams();
    params.set("next", next);
    if (language) {
      params.set("lang", language);
    }
    return `/auth/login?${params.toString()}`;
  }

  function showSessionExpiredModal() {
    if (!sessionExpiredModal) {
      return;
    }
    if (!sessionExpiredModal.open && typeof sessionExpiredModal.showModal === "function") {
      sessionExpiredModal.showModal();
    }
    if (sessionExpiredSignin && typeof sessionExpiredSignin.focus === "function") {
      sessionExpiredSignin.focus();
    }
  }

  function handleSessionExpired() {
    if (sessionExpired) {
      return;
    }
    sessionExpired = true;
    stopPolling();

    const loginUrl = buildSessionLoginUrl();
    document.querySelectorAll(".session-expired-signin").forEach((link) => {
      link.setAttribute("href", loginUrl);
    });

    if (sessionExpiredBanner) {
      sessionExpiredBanner.hidden = false;
    }
    if (sessionExpiredModal) {
      showSessionExpiredModal();
    } else if (!sessionExpiredBanner) {
      showToast(T("Your session has expired"), "warning");
    }
  }

  function escapeHtml(value) {
    return String(value)
      .replaceAll("&", "&amp;")
      .replaceAll("<", "&lt;")
      .replaceAll(">", "&gt;")
      .replaceAll('"', "&quot;")
      .replaceAll("'", "&#39;");
  }

  // ── Timestamps: render server UTC stamps in the viewer's local time ──

  function parseUtcTimestamp(rawValue) {
    const raw = String(rawValue || "").trim();
    if (!raw) {
      return null;
    }

    const parsed = new Date(raw);
    if (!Number.isNaN(parsed.getTime())) {
      return parsed;
    }

    const compact = raw.match(/(\d{14})/);
    if (!compact) {
      return null;
    }

    const value = compact[1];
    return new Date(Date.UTC(
      Number(value.slice(0, 4)),
      Number(value.slice(4, 6)) - 1,
      Number(value.slice(6, 8)),
      Number(value.slice(8, 10)),
      Number(value.slice(10, 12)),
      Number(value.slice(12, 14)),
    ));
  }

  function localizeDisplayedTimestamps() {
    const nodes = Array.from(document.querySelectorAll(".js-local-timestamp[data-utc-timestamp]"));
    const parsed = nodes
      .map((node) => ({ node, date: parseUtcTimestamp(node.getAttribute("data-utc-timestamp")) }))
      .filter((entry) => entry.date);

    if (parsed.length === 0) {
      return;
    }

    const includeYear = new Set(parsed.map((entry) => entry.date.getFullYear())).size > 1;
    parsed.forEach(({ node, date }) => {
      node.textContent = new Intl.DateTimeFormat(locale, {
        month: "short",
        day: "numeric",
        hour: "numeric",
        minute: "2-digit",
        hour12: locale === "en-US",
        ...(includeYear ? { year: "numeric" } : {}),
      }).format(date);
      node.title = `${new Intl.DateTimeFormat(locale, {
        month: "short",
        day: "numeric",
        year: "numeric",
        hour: "numeric",
        minute: "2-digit",
        hour12: locale === "en-US",
        timeZone: "UTC",
      }).format(date)} UTC`;
    });
  }

  // ── Toasts + confirm modal ──

  const spriteHref =
    document.querySelector('use[href*="core-icons.svg"]')?.getAttribute("href")?.split("#")[0] || "";
  const TOAST_ICON = {
    success: "check",
    error: "alert-circle",
    warning: "alert-triangle",
    info: "info",
  };

  function showToast(text, tone = "info") {
    if (!toastRoot || !text) {
      return;
    }
    const safeTone = Object.prototype.hasOwnProperty.call(TOAST_ICON, tone) ? tone : "info";
    const toast = document.createElement("div");
    toast.className = spriteHref ? `toast has-icon toast--${safeTone}` : `toast toast--${safeTone}`;
    const iconMarkup = spriteHref
      ? `<svg aria-hidden="true"><use href="${escapeHtml(spriteHref)}#${TOAST_ICON[safeTone]}"></use></svg>`
      : "";
    const closeMarkup = spriteHref
      ? `<svg aria-hidden="true"><use href="${escapeHtml(spriteHref)}#close"></use></svg>`
      : "×";
    toast.innerHTML = `${iconMarkup}<div class="toast__row"><span>${escapeHtml(text)}</span><button type="button" class="icon-action toast__close" aria-label="${H("Dismiss notification")}">${closeMarkup}</button></div>`;
    toastRoot.appendChild(toast);

    const remove = () => {
      toast.classList.add("toast-leave");
      setTimeout(() => toast.remove(), 180);
    };
    toast.querySelector(".toast__close").addEventListener("click", remove);
    setTimeout(remove, 5200);
  }

  // One modal serves every confirmation, so each open sets every label and
  // the confirm button's tone (destructive actions keep the danger red and
  // "Keep"; sign-out is primary with "Cancel"), and clears the previous
  // result: Escape closes without setting one, and a stale "confirm" left
  // from an earlier open must not count as a yes. A cancelled confirmation
  // puts focus back on the control that opened it (Safari does not focus a
  // clicked button, so the dialog alone would return focus to the page).
  function openConfirmModal({ title, message, confirmLabel = T("Confirm"), cancelLabel = T("Keep"), tone = "danger", opener, submitCallback }) {
    if (!confirmModal || !confirmModalText) {
      submitCallback();
      return;
    }
    if (confirmModalTitle) {
      confirmModalTitle.textContent = title;
    }
    if (confirmModalAction) {
      confirmModalAction.textContent = confirmLabel;
      confirmModalAction.classList.toggle("btn-danger", tone === "danger");
      confirmModalAction.classList.toggle("btn-primary", tone === "primary");
    }
    if (confirmModalCancel) {
      confirmModalCancel.textContent = cancelLabel;
    }
    confirmModalText.textContent = message;
    confirmModal.returnValue = "";
    confirmModal.showModal();
    confirmModal.addEventListener(
      "close",
      () => {
        if (confirmModal.returnValue === "confirm") {
          submitCallback();
        } else if (opener && opener.isConnected) {
          opener.focus();
        }
      },
      { once: true },
    );
  }

  function confirmFormSubmit(form, options) {
    form.addEventListener("submit", (event) => {
      if (form.dataset.confirmed === "yes") {
        delete form.dataset.confirmed;
        return;
      }
      event.preventDefault();
      openConfirmModal({
        ...options,
        opener: event.submitter || form.querySelector('[type="submit"]'),
        submitCallback: () => {
          form.dataset.confirmed = "yes";
          form.requestSubmit();
        },
      });
    });
  }

  // ── Upload: drop or pick a file and it uploads immediately ──

  function startUpload() {
    if (!inputUploadForm || !nativeInput || nativeInput.files.length === 0) {
      return;
    }
    if (fileError) {
      fileError.textContent = "";
    }
    if (dropzoneStatus) {
      const names = Array.from(nativeInput.files).map((file) => file.name).join(", ");
      dropzoneStatus.textContent = T("Uploading {0}…",names);
    }
    if (fileDropzone) {
      fileDropzone.classList.add("is-disabled");
      fileDropzone.setAttribute("aria-disabled", "true");
    }
    inputUploadForm.submit();
  }

  if (nativeInput) {
    nativeInput.addEventListener("change", startUpload);
  }

  if (fileDropzone && nativeInput) {
    fileDropzone.addEventListener("click", () => {
      if (fileDropzone.getAttribute("aria-disabled") === "true") return;
      nativeInput.click();
    });
    fileDropzone.addEventListener("keydown", (event) => {
      if (fileDropzone.getAttribute("aria-disabled") === "true") return;
      if (event.key === "Enter" || event.key === " ") {
        event.preventDefault();
        nativeInput.click();
      }
    });

    ["dragenter", "dragover"].forEach((eventName) => {
      fileDropzone.addEventListener(eventName, (event) => {
        event.preventDefault();
        if (fileDropzone.getAttribute("aria-disabled") === "true") return;
        fileDropzone.classList.add("is-dragover");
      });
    });

    ["dragleave", "drop"].forEach((eventName) => {
      fileDropzone.addEventListener(eventName, (event) => {
        event.preventDefault();
        fileDropzone.classList.remove("is-dragover");
      });
    });

    fileDropzone.addEventListener("drop", (event) => {
      if (fileDropzone.getAttribute("aria-disabled") === "true") return;
      const dropped = event.dataTransfer && event.dataTransfer.files;
      if (dropped && dropped.length > 0) {
        nativeInput.files = dropped;
        startUpload();
      }
    });
  }

  // ── Run + input-file actions ──

  if (queueJobForm && queueJobBtn) {
    queueJobForm.addEventListener("submit", () => {
      queueJobBtn.disabled = true;
      queueJobBtn.textContent = T("Starting…");
    });
  }

  // ── File card selection + ready section ─────────────────────────────

  function parseBreakdown(card) {
    if (!card || !card.dataset.breakdown) return null;
    try {
      return JSON.parse(card.dataset.breakdown);
    } catch (e) {
      return null;
    }
  }

  function updateReadySection() {
    const checkedRadio = document.querySelector('input[name="input_file"]:checked');
    const emptyEl = document.getElementById("ready-empty");
    const contentEl = document.getElementById("ready-content");
    const fileNameEl = document.getElementById("ready-file-name");
    const compBarEl = document.getElementById("ready-comp-bar");
    const rowsEl = document.getElementById("ready-rows");
    const fileTypesEl = document.getElementById("ready-file-types");

    document.querySelectorAll(".filecard").forEach((card) => {
      const r = card.querySelector('input[name="input_file"]');
      card.classList.toggle("is-selected", !!(r && r.checked));
    });

    if (checkedRadio) {
      const card = checkedRadio.closest(".filecard");
      if (emptyEl) emptyEl.hidden = true;
      if (contentEl) contentEl.hidden = false;
      if (fileNameEl) fileNameEl.textContent = checkedRadio.value;

      const data = parseBreakdown(card);
      const types = (data && data.types) || [];
      if (compBarEl) {
        compBarEl.innerHTML = types
          .map((t) => `<span class="comp-seg ${t.seg}" data-pct="${t.pct}"></span>`)
          .join("");
        applySegmentWidths(compBarEl);
        compBarEl.hidden = types.length === 0;
      }
      if (rowsEl) {
        rowsEl.innerHTML = `<strong>${H(data?.total === 1 ? "1 row" : "{0} rows", data?.total || 0)}</strong>`;
        rowsEl.hidden = types.length === 0;
      }
      if (fileTypesEl) {
        fileTypesEl.innerHTML = types
          .map(
            (t) =>
              `<span class="tchip"><span class="tdot ${t.seg}"></span>${H(t.label)} <b>${N(t.count)}</b></span>`
          )
          .join("");
      }
      if (queueJobBtn) queueJobBtn.disabled = false;
    } else {
      if (emptyEl) emptyEl.hidden = false;
      if (contentEl) contentEl.hidden = true;
      if (queueJobBtn) queueJobBtn.disabled = true;
    }
  }

  document.querySelectorAll(".filecard").forEach((card) => {
    card.addEventListener("click", (e) => {
      if (e.target.closest(".fc-actions")) return;
      const radio = card.querySelector('input[name="input_file"]');
      if (radio && !radio.checked) {
        radio.checked = true;
        updateReadySection();
      }
    });
  });

  document.querySelectorAll('input[name="input_file"]').forEach((radio) => {
    radio.addEventListener("change", updateReadySection);
  });

  // ── File search ──────────────────────────────────────────────────────

  const fileSearch = document.getElementById("file-search");
  const filesNoMatch = document.getElementById("files-no-match");
  if (fileSearch) {
    fileSearch.addEventListener("input", () => {
      const q = fileSearch.value.trim().toLowerCase();
      let visible = 0;
      document.querySelectorAll(".filecard").forEach((card) => {
        const name = (card.dataset.filename || "").toLowerCase();
        const show = !q || name.includes(q);
        card.style.display = show ? "" : "none";
        if (show) visible++;
      });
      if (filesNoMatch) filesNoMatch.hidden = visible > 0 || !q;
    });
  }

  updateReadySection();

  const renameModal = document.getElementById("rename-modal");
  const renameOldName = document.getElementById("rename-old-name");
  const renameNewName = document.getElementById("rename-new-name");
  const renameCancel = document.getElementById("rename-cancel");

  document.querySelectorAll(".js-rename-input").forEach((button) => {
    button.addEventListener("click", () => {
      const name = button.dataset.filename || "";
      if (!name || !renameModal || !renameOldName || !renameNewName) {
        return;
      }
      renameOldName.value = name;
      renameNewName.value = name;
      renameModal.showModal();
      const dot = name.lastIndexOf(".");
      renameNewName.setSelectionRange(0, dot > 0 ? dot : name.length);
      renameNewName.focus();
    });
  });

  if (renameCancel && renameModal) {
    renameCancel.addEventListener("click", () => renameModal.close());
  }

  document.querySelectorAll(".js-delete-input").forEach((button) => {
    button.addEventListener("click", () => {
      const name = button.dataset.filename || "";
      if (!name || !deleteInputForm || !deleteInputFilename) {
        return;
      }
      openConfirmModal({
        title: T("Delete input file?"),
        message: T("Delete {0}? This cannot be undone.",name),
        confirmLabel: T("Delete"),
        submitCallback: () => {
          deleteInputFilename.value = name;
          deleteInputForm.submit();
        },
      });
    });
  });

  document.querySelectorAll(".js-confirm-cancel").forEach((form) => {
    confirmFormSubmit(form, {
      title: T("Cancel run?"),
      message: T("Stop {0}? Progress so far is kept.",form.dataset.jobId || T("this run")),
      confirmLabel: T("Cancel run"),
    });
  });

  document.querySelectorAll(".js-confirm-job-delete").forEach((form) => {
    confirmFormSubmit(form, {
      title: T("Delete run?"),
      message: T("Delete {0} and its results? This cannot be undone.",form.dataset.jobId || T("this run")),
      confirmLabel: T("Delete"),
    });
  });

  // Signing out asks first. It ends the session at Auth (central mode's
  // RP-initiated logout, or the auth host's logout in elcano mode), so every
  // app is signed out, not only Lens. Without script the header button
  // still posts the same form straight away.
  document.querySelectorAll(".js-confirm-sign-out").forEach((form) => {
    confirmFormSubmit(form, {
      title: T("Sign out?"),
      message: T("You'll be signed out of all your apps, not just Lens."),
      confirmLabel: T("Sign out"),
      cancelLabel: T("Cancel"),
      tone: "primary",
    });
  });

  // ── Live progress: table rows + monitor modal ──

  const BADGE_VARIANT = {
    queued: "badge-pending",
    idle: "badge-pending",
    running: "badge-running",
    pausing: "badge-warning",
    paused: "badge-warning",
    cancelling: "badge-warning",
    completed: "badge-success",
    failed: "badge-danger",
    cancelled: "badge-cancelled",
    archived: "badge-cancelled",
  };

  function setBadge(node, statusText) {
    if (!node) {
      return;
    }
    const safe = (statusText || "idle").toLowerCase();
    const variant = BADGE_VARIANT[safe] || "badge-pending";
    node.className = `badge ${variant}`;
    node.textContent = T(safe);
  }

  function formatElapsed(seconds) {
    const safe = Math.max(0, Math.floor(seconds));
    if (safe < 60) {
      return T("{0} s",safe);
    }
    if (safe < 3600) {
      return T("{0} min {1} s",Math.floor(safe / 60), safe % 60);
    }
    return T("{0} h {1} min",Math.floor(safe / 3600), Math.floor((safe % 3600) / 60));
  }

  // Fallback per-item retry cost (single-session headless Chrome, ~15s per
  // site). The server sends it as progress.retry_seconds_per_item; keep in
  // sync with web_service.py.
  const DEEP_RETRY_SECONDS_PER_ITEM = 15;

  function estimateEta(progress, startedAt, status, pausedSeconds = 0) {
    const normalizedStatus = String(status || "").toLowerCase();
    if (["completed", "failed", "cancelled", "archived"].includes(normalizedStatus)) {
      return T("Done");
    }
    if (normalizedStatus === "queued") {
      return T("Queued");
    }
    if (normalizedStatus === "paused") {
      return T("Paused");
    }
    if (normalizedStatus === "pausing") {
      return T("Pausing…");
    }

    const total = Number(progress.total_domains || 0);
    const processed = Number(progress.processed || 0);
    const retrying = Number(progress.retrying || 0);
    const attempts = processed + retrying;

    if (!startedAt || total <= 0 || attempts <= 0) {
      return T("Estimating…");
    }

    const started = new Date(startedAt);
    if (Number.isNaN(started.getTime())) {
      return T("Estimating…");
    }

    const elapsed = (Date.now() - started.getTime()) / 1000 - Number(pausedSeconds || 0);
    if (elapsed <= 5) {
      return T("Estimating…");
    }

    // Two-rate model: unattempted items at the measured fast-crawl rate,
    // plus a fixed retry-pass cost for each item queued for retry.
    const retrySeconds =
      Number(progress.retry_seconds_per_item) || DEEP_RETRY_SECONDS_PER_ITEM;
    const fastRate = elapsed / attempts;
    const remainingFresh = Math.max(0, total - attempts);
    const remaining = remainingFresh * fastRate + retrying * retrySeconds;

    if (remaining < 60) {
      return T("< 1m left");
    }
    if (remaining < 3600) {
      return T("~{0} min left",Math.round(remaining / 60));
    }
    return T("~{0} h {1} min left",Math.floor(remaining / 3600), Math.round((remaining % 3600) / 60));
  }

  function setBarSegments(container, progress) {
    if (!container) {
      return;
    }
    const total = Number(progress.total_domains || 0);
    const seg = (count) => (total > 0 ? Math.min(100, (count / total) * 100) : 0);
    const ok = container.querySelector(".bar-seg--ok");
    const retry = container.querySelector(".bar-seg--retry");
    const fail = container.querySelector(".bar-seg--fail");
    if (ok) {
      ok.style.width = `${seg(Number(progress.successful || 0))}%`;
    }
    if (retry) {
      retry.style.width = `${seg(Number(progress.retrying || 0))}%`;
    }
    if (fail) {
      fail.style.width = `${seg(Number(progress.errors || 0))}%`;
    }
  }

  function renderRowResults(jobRow, job) {
    const resultsCell = jobRow.querySelector('td:nth-last-child(2) .input-file-actions');
    if (!resultsCell) return;
    const title = String(job.name || "").trim() || String(job.id || "");
    const parts = [];
    if (job.output_file) {
      const dlIcon = spriteHref ? `<svg aria-hidden="true"><use href="${escapeHtml(spriteHref)}#download"></use></svg>` : "↓";
      parts.push(
        `<a class="icon-action" href="/files/download/outputs/${encodeURIComponent(job.output_file)}" aria-label="${H("Download results for {0}", title)}" title="${H("Download results (CSV)")}">${dlIcon}</a>`,
      );
    }
    if (job.category_file) {
      parts.push(
        `<a class="btn btn-ghost btn-sm" href="/files/download/outputs/${encodeURIComponent(job.category_file)}" title="${H("Download custom category definitions (JSON)")}">${H("Categories")}</a>`,
      );
    }
    if (job.log_file) {
      const logIcon = spriteHref ? `<svg aria-hidden="true"><use href="${escapeHtml(spriteHref)}#file-text"></use></svg>` : "log";
      parts.push(
        `<a class="icon-action subtle" href="/files/download/outputs/${encodeURIComponent(job.log_file)}" aria-label="${H("Download log for {0}", title)}" title="${H("Download log")}">${logIcon}</a>`,
      );
    }
    resultsCell.innerHTML = parts.join("");
  }

  function renderRowActions(jobRow, job) {
    const actions = jobRow.querySelector('td:last-child .input-file-actions');
    if (!actions) return;
    const status = String(job.status || "").toLowerCase();
    const id = String(job.id || "");
    const encId = encodeURIComponent(id);
    const title = String(job.name || "").trim() || id;
    const hasName = String(job.name || "").trim() !== "";
    const isActive = ["queued", "running", "pausing", "paused", "cancelling"].includes(status);
    const canPause = status === "running" || status === "queued";
    const canResume = status === "paused";
    const canPrioritize = status === "queued" && Number(job.queue_position || 0) > 1;

    const parts = [];
    parts.push(
      `<button type="button" class="icon-action js-view-job" data-job-id="${escapeHtml(id)}" data-job-name="${hasName ? escapeHtml(title) : ""}" aria-label="${H("Watch {0} live", title)}" title="${H("Watch live")}">` +
      `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M2 12s3.5-6 10-6 10 6 10 6-3.5 6-10 6-10-6-10-6z"></path><circle cx="12" cy="12" r="3"></circle></svg></button>`,
    );
    if (canPrioritize) {
      const upIcon = spriteHref ? `<svg aria-hidden="true"><use href="${escapeHtml(spriteHref)}#arrow-up"></use></svg>` : "↑";
      parts.push(
        `<form method="post" action="/jobs/${encId}/prioritize">${csrfField}` +
        `<button class="icon-action" type="submit" aria-label="${H("Move {0} to front of queue", title)}" title="${H("Run next (move to front of queue)")}">${upIcon}</button></form>`,
      );
    }
    if (canPause) {
      parts.push(
        `<form method="post" action="/jobs/${encId}/pause">${csrfField}` +
        `<button class="icon-action" type="submit" aria-label="${H("Pause {0}", title)}" title="${H("Pause (keeps progress)")}">` +
        `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="6" y="4" width="4" height="16" rx="1"></rect><rect x="14" y="4" width="4" height="16" rx="1"></rect></svg></button></form>`,
      );
    }
    if (canResume) {
      parts.push(
        `<form method="post" action="/jobs/${encId}/resume">${csrfField}` +
        `<button class="icon-action" type="submit" aria-label="${H("Resume {0}", title)}" title="${H("Resume")}">` +
        `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><polygon points="6 4 20 12 6 20 6 4"></polygon></svg></button></form>`,
      );
    }
    if (isActive) {
      const stopIcon = spriteHref ? `<svg aria-hidden="true"><use href="${escapeHtml(spriteHref)}#stop"></use></svg>` : "■";
      parts.push(
        `<form method="post" action="/jobs/${encId}/cancel" class="js-confirm-cancel" data-job-id="${escapeHtml(title)}">${csrfField}` +
        `<button class="icon-action danger" type="submit" aria-label="${H("Cancel {0}", title)}" title="${H("Cancel")}">${stopIcon}</button></form>`,
      );
    } else {
      const trashIcon = spriteHref ? `<svg aria-hidden="true"><use href="${escapeHtml(spriteHref)}#trash"></use></svg>` : "×";
      parts.push(
        `<form method="post" action="/jobs/${encId}/delete" class="js-confirm-job-delete" data-job-id="${escapeHtml(title)}">${csrfField}` +
        `<button class="icon-action danger" type="submit" aria-label="${H("Delete {0}", title)}" title="${H("Delete run and results")}">${trashIcon}</button></form>`,
      );
    }
    actions.innerHTML = parts.join("");
    const viewBtn = actions.querySelector(".js-view-job");
    if (viewBtn) {
      viewBtn.addEventListener("click", () => openMonitorModal(viewBtn.dataset.jobId, viewBtn.dataset.jobName));
    }
    const cancelForm = actions.querySelector(".js-confirm-cancel");
    if (cancelForm) {
      confirmFormSubmit(cancelForm, {
        title: T("Cancel run?"),
        message: T("Stop {0}? Progress so far is kept.", cancelForm.dataset.jobId || T("this run")),
        confirmLabel: T("Cancel run"),
      });
    }
    const deleteForm = actions.querySelector(".js-confirm-job-delete");
    if (deleteForm) {
      confirmFormSubmit(deleteForm, {
        title: T("Delete run?"),
        message: T("Delete {0} and its results? This cannot be undone.", deleteForm.dataset.jobId || T("this run")),
        confirmLabel: T("Delete"),
      });
    }
  }

  function updateQueueRowProgress(job, progress) {
    if (!job || !job.id) {
      return;
    }

    const jobRow = document.querySelector(`.panel-runs tbody tr[data-job-id="${CSS.escape(String(job.id))}"]`);
    if (!jobRow) {
      return;
    }

    const total = Number(progress.total_domains || 0);
    const processed = Number(progress.processed || 0);

    setBarSegments(jobRow.querySelector(".queue-progress-bar"), progress);

    const text = jobRow.querySelector(".queue-progress-text");
    if (text) {
      const retrying = Number(progress.retrying || 0);
      if (total > 0) {
        text.textContent = retrying > 0
          ? T("{0} / {1} · {2} to retry",processed,total,retrying)
          : T("{0} / {1}",processed,total);
      } else if (processed > 0) {
        text.textContent = T("{0} processed",processed);
      } else if (job.status === "queued") {
        text.textContent = T("Waiting");
      } else {
        text.textContent = T("Starting…");
      }
    }

    const eta = jobRow.querySelector(".queue-progress-eta");
    if (eta) {
      eta.textContent = estimateEta(progress, job.started_at, job.status, job.paused_seconds);
    }

    const prevStatus = String(jobRow.dataset.status || "").toLowerCase();
    const nextStatus = String(job.status || "").toLowerCase();
    const prevPos = jobRow.dataset.queuePosition || "";
    const nextPos = job.queue_position ? String(job.queue_position) : "";
    setBadge(jobRow.querySelector("[data-status-badge], .badge"), job.status);
    jobRow.dataset.status = nextStatus;
    jobRow.dataset.queuePosition = nextPos;
    if (eta && nextStatus === "queued" && Number(job.queue_position || 0) > 0) {
      eta.textContent = T("Queued #{0}", Number(job.queue_position));
    }
    // Update the row's action controls and result links in place without reloading
    // the page so an in-progress Analyze form or file selection is never lost.
    if ((prevStatus && prevStatus !== nextStatus) || (nextStatus === "queued" && prevPos !== nextPos)) {
      renderRowResults(jobRow, job);
      renderRowActions(jobRow, job);
    }
  }

  function updateLiveProgress(progress, hasJob) {
    const liveBar = document.querySelector("#live-progress .live-progress-bar");
    if (!liveProgressSummary) {
      return;
    }
    if (!hasJob) {
      setBarSegments(liveBar, {});
      liveProgressSummary.textContent = T("No progress data yet.");
      return;
    }

    const total = Number(progress.total_domains || 0);
    const processed = Number(progress.processed || 0);
    const successful = Number(progress.successful || 0);
    const errors = Number(progress.errors || 0);
    const retrying = Number(progress.retrying || 0);
    setBarSegments(liveBar, progress);

    if (total > 0) {
      const retryDetail = retrying > 0
        ? `<span class="progress-retry">${H("{0} to retry",retrying)}</span>`
        : "";
      liveProgressSummary.innerHTML =
        `<span class="progress-counter">${H("{0} / {1}",processed,total)}</span>` +
        `<span class="progress-detail">` +
        `<span class="progress-success">${H("{0} classified",successful)}</span>` +
        `<span class="progress-fail">${H("{0} failed",errors)}</span>` +
        retryDetail +
        `</span>`;
    } else if (processed > 0) {
      liveProgressSummary.textContent = T("{0} processed",processed);
    } else {
      liveProgressSummary.textContent = T("Starting…");
    }
  }

  function openMonitorModal(jobId, jobName) {
    if (sessionExpired) {
      showSessionExpiredModal();
      return;
    }
    if (!monitorModal || !jobId) {
      return;
    }
    activeMonitorJobId = jobId;
    if (monitorJobId) {
      monitorJobId.textContent = String(jobName || "").trim() || String(jobId);
    }
    if (monitorJobInput) {
      monitorJobInput.textContent = T("Input: loading…");
    }
    if (monitorJobTiming) {
      monitorJobTiming.textContent = T("Elapsed — · ETA —");
    }
    setBadge(monitorJobStatus, "queued");
    updateLiveProgress({}, false);
    if (liveLog) {
      liveLog.textContent = T("Loading log output…");
      liveLog.classList.remove("is-active");
    }
    const completionBanner = document.getElementById("monitor-completion-banner");
    if (completionBanner) {
      completionBanner.innerHTML = "";
      completionBanner.hidden = true;
    }
    if (!monitorModal.open) {
      monitorModal.showModal();
    }
    pollActiveJob().catch(() => {});
  }

  async function pollActiveJob() {
    if (sessionExpired || !monitorModal || !monitorModal.open || !activeMonitorJobId) {
      return;
    }

    const query = `?job_id=${encodeURIComponent(activeMonitorJobId)}`;
    const response = await fetch(`/api/jobs/live${query}`, { credentials: "same-origin" });
    if (response.status === 401) {
      handleSessionExpired();
      return;
    }
    if (sessionExpired) {
      return;
    }
    if (!response.ok) {
      if (monitorJobTiming) {
        monitorJobTiming.textContent = T("Live view unavailable");
      }
      updateLiveProgress({}, false);
      return;
    }

    const payload = await response.json();
    if (!payload.job) {
      if (monitorJobTiming) {
        monitorJobTiming.textContent = T(payload.message || "No active data");
      }
      setBadge(monitorJobStatus, "idle");
      updateLiveProgress({}, false);
      if (liveLog) {
        liveLog.textContent = T("No log output yet.");
        liveLog.classList.remove("is-active");
      }
      return;
    }

    if (monitorJobId) {
      monitorJobId.textContent = String(payload.job.name || "").trim() || String(payload.job.id);
    }
    if (monitorJobInput) {
      monitorJobInput.textContent = T("Input: {0}",payload.job.input_file || T("unknown"));
    }
    if (monitorJobTiming) {
      const normalizedStatus = String(payload.job.status || "").toLowerCase();
      const isTerminal = ["completed", "failed", "cancelled"].includes(normalizedStatus);
      const started = payload.job.started_at ? new Date(payload.job.started_at) : null;
      const finished = payload.job.finished_at ? new Date(payload.job.finished_at) : null;
      const pausedSecs = Number(payload.job.paused_seconds || 0);
      let elapsed = "—";
      if (isTerminal && started && finished && !Number.isNaN(started.getTime()) && !Number.isNaN(finished.getTime())) {
        elapsed = formatElapsed((finished.getTime() - started.getTime()) / 1000 - pausedSecs);
      } else if (started && !Number.isNaN(started.getTime())) {
        elapsed = formatElapsed((Date.now() - started.getTime()) / 1000 - pausedSecs);
      }
      const eta = estimateEta(payload.progress || {}, payload.job.started_at, payload.job.status, payload.job.paused_seconds);
      monitorJobTiming.textContent = T("Elapsed {0} · ETA {1}",elapsed,eta);
    }

    updateQueueRowProgress(payload.job, payload.progress || {});
    setBadge(monitorJobStatus, payload.job.status);
    updateLiveProgress(payload.progress || {}, true);

    const lines = payload.log_lines || [];
    if (liveLog) {
      liveLog.textContent = lines.length ? lines.join("\n") : T("No log output yet.");
      liveLog.scrollTop = liveLog.scrollHeight;
      liveLog.classList.toggle("is-active", payload.job.status === "running");
    }

    const completionBanner = document.getElementById("monitor-completion-banner");
    if (completionBanner) {
      const normalizedStatus = String(payload.job.status || "").toLowerCase();
      if (["completed", "failed", "cancelled"].includes(normalizedStatus)) {
        const prog = payload.progress || {};
        const s = Number(prog.successful || 0);
        const e = Number(prog.errors || 0);
        const t = Number(prog.total_domains || 0);
        const started = payload.job.started_at ? new Date(payload.job.started_at) : null;
        const finished = payload.job.finished_at ? new Date(payload.job.finished_at) : null;
        const pausedSecs = Number(payload.job.paused_seconds || 0);
        let durationText = "—";
        if (started && finished && !Number.isNaN(started.getTime()) && !Number.isNaN(finished.getTime())) {
          durationText = formatElapsed((finished.getTime() - started.getTime()) / 1000 - pausedSecs);
        }

        completionBanner.className =
          normalizedStatus === "failed"
            ? "alert alert--destructive"
            : normalizedStatus === "cancelled"
              ? "alert alert--warning"
              : "alert alert--success";
        completionBanner.innerHTML =
          `<div class="completion-grid">` +
          `<div class="completion-stat"><span class="completion-label">${H("Total")}</span><span class="completion-value">${N(t)}</span></div>` +
          `<div class="completion-stat"><span class="completion-label">${H("Succeeded")}</span><span class="completion-value completion-success">${N(s)}</span></div>` +
          `<div class="completion-stat"><span class="completion-label">${H("Failed")}</span><span class="completion-value completion-fail">${N(e)}</span></div>` +
          `<div class="completion-stat"><span class="completion-label">${H("Duration")}</span><span class="completion-value">${durationText}</span></div>` +
          `</div>`;
        completionBanner.hidden = false;
      } else {
        completionBanner.innerHTML = "";
        completionBanner.hidden = true;
      }
    }
  }

  async function pollQueueJobs() {
    if (sessionExpired || queuePollInFlight) {
      return;
    }
    const hasActiveRows = document.querySelector(
      '.panel-runs tbody tr[data-status="queued"], .panel-runs tbody tr[data-status="running"], .panel-runs tbody tr[data-status="pausing"], .panel-runs tbody tr[data-status="paused"], .panel-runs tbody tr[data-status="cancelling"]',
    );
    if (!hasActiveRows) {
      return;
    }

    queuePollInFlight = true;
    try {
      const response = await fetch("/api/jobs/queue", { credentials: "same-origin" });
      if (response.status === 401) {
        handleSessionExpired();
        return;
      }
      if (sessionExpired || !response.ok) {
        return;
      }

      const payload = await response.json();
      const jobs = Array.isArray(payload.jobs) ? payload.jobs : [];
      jobs.forEach((job) => {
        updateQueueRowProgress(job, job.progress || {});
      });
    } finally {
      queuePollInFlight = false;
    }
  }

  if (sessionExpiredDismiss && sessionExpiredModal) {
    sessionExpiredDismiss.addEventListener("click", () => {
      sessionExpiredModal.close();
    });
  }
  if (sessionExpiredModal) {
    sessionExpiredModal.addEventListener("close", () => {
      const bannerAction = sessionExpiredBanner?.querySelector(".session-expired-signin");
      if (bannerAction && sessionExpiredBanner && !sessionExpiredBanner.hidden && typeof bannerAction.focus === "function") {
        bannerAction.focus();
      }
    });
  }

  if (monitorModalClose && monitorModal) {
    monitorModalClose.addEventListener("click", () => {
      monitorModal.close();
    });
    monitorModal.addEventListener("close", () => {
      activeMonitorJobId = null;
    });
  }

  document.querySelectorAll(".js-view-job").forEach((button) => {
    button.addEventListener("click", () => {
      openMonitorModal(button.dataset.jobId, button.dataset.jobName);
    });
  });

  pollQueueJobs().catch(() => {});
  pollTimer = setInterval(() => {
    if (sessionExpired) {
      stopPolling();
      return;
    }
    pollActiveJob().catch(() => {});
    pollQueueJobs().catch(() => {});
  }, 2000);

  // ── Flash messages from redirects ──

  if (flashData) {
    const message = flashData.dataset.message || "";
    const error = flashData.dataset.error || "";
    const filesMessage = flashData.dataset.filesMessage || "";
    const filesError = flashData.dataset.filesError || "";
    if (message) {
      showToast(message, "success");
    }
    if (error) {
      showToast(error, "error");
    }
    if (filesMessage) {
      showToast(filesMessage, "success");
    }
    if (filesError) {
      showToast(filesError, "error");
      if (fileError) {
        fileError.textContent = filesError;
      }
    }
  }

  const url = new URL(window.location.href);
  const flashParams = ["message", "error", "files_message", "files_error", "files_scope"];
  if (flashParams.some((param) => url.searchParams.has(param))) {
    flashParams.forEach((param) => url.searchParams.delete(param));
    window.history.replaceState({}, "", `${url.pathname}${url.search ? url.search : ""}`);
  }

  localizeDisplayedTimestamps();

  // ── Advanced settings persistence ──────────────────────────────────
  // Remember the model / research-fallback choice per browser so a tweak
  // sticks for the next run instead of silently resetting to defaults.
  (function persistAdvancedSettings() {
    const storageKey = "lens-advanced-settings";
    const modelSelect = document.getElementById("llm-model-select");
    const researchCheck = document.getElementById("research-fallback-check");
    const deepCheck = document.getElementById("deep-retry-check");
    const researchModelSelect = document.getElementById("research-model-select");
    const advanced = document.querySelector(".run-advanced");
    if (!modelSelect || !researchCheck || !advanced) return;

    const restoreSelect = (select, value) => {
      if (
        select &&
        typeof value === "string" &&
        [...select.options].some((opt) => opt.value === value)
      ) {
        select.value = value;
      }
    };

    // One-time: a browser that saved the previous shipped default follows the
    // new one. The epoch is stamped on the next save, so a later explicit
    // pick of that same slug is kept.
    const modelEpoch = "gpt-luna-latest";
    const previousDefaults = (modelSelect.dataset.previousDefaults || "")
      .split(",")
      .map((item) => item.trim())
      .filter(Boolean);

    let saved = null;
    try {
      saved = JSON.parse(window.localStorage.getItem(storageKey) || "null");
    } catch (error) {
      saved = null;
    }
    let migratedModel = false;
    if (saved && typeof saved === "object" && saved.modelEpoch !== modelEpoch) {
      if (previousDefaults.includes(saved.model)) {
        delete saved.model;
        migratedModel = true;
      }
    }
    // Same one-time migration for the research model (Sonar Pro -> Sonar).
    const researchEpoch = "sonar";
    const previousResearchDefaults = ((researchModelSelect && researchModelSelect.dataset.previousDefaults) || "")
      .split(",")
      .map((item) => item.trim())
      .filter(Boolean);
    if (saved && typeof saved === "object" && saved.researchEpoch !== researchEpoch) {
      if (previousResearchDefaults.includes(saved.researchModel)) {
        delete saved.researchModel;
        migratedModel = true;
      }
    }
    const deepEpoch = "deep-off";
    if (saved && typeof saved === "object" && saved.deepEpoch !== deepEpoch) {
      if (saved.deep === true) {
        delete saved.deep;
        migratedModel = true;
      }
    }
    if (saved && typeof saved === "object") {
      restoreSelect(modelSelect, saved.model);
      restoreSelect(researchModelSelect, saved.researchModel);
      // A disabled box means config.json turned that pass off on this Lens.
      if (typeof saved.research === "boolean" && !researchCheck.disabled) {
        researchCheck.checked = saved.research;
      }
      if (deepCheck && typeof saved.deep === "boolean" && !deepCheck.disabled) {
        deepCheck.checked = saved.deep;
      }
      // Non-default choices restored: open the panel so they're visible,
      // not silently applied.
      const researchModelChanged =
        researchModelSelect &&
        researchModelSelect.value !== researchModelSelect.options[0].value;
      if (
        modelSelect.value !== modelSelect.options[0].value ||
        researchModelChanged ||
        (!researchCheck.checked && !researchCheck.disabled) ||
        (deepCheck && !deepCheck.disabled && deepCheck.checked !== deepCheck.defaultChecked)
      ) {
        advanced.setAttribute("open", "");
      }
    }

    // CTV always researches, even when website fallback is disabled. Keep the
    // model enabled so the browser submits the selected value for either path.
    // A disabled box is config.json's setting, not the user's choice: keep
    // whatever they chose before (if anything), never record the disabled
    // state, so the box follows config.json again once the pass is turned on.
    const choice = (box, previous) => {
      if (!box) return undefined;
      return box.disabled ? previous : box.checked;
    };
    const save = () => {
      try {
        window.localStorage.setItem(
          storageKey,
          JSON.stringify({
            model: modelSelect.value,
            research: choice(researchCheck, saved ? saved.research : undefined),
            deep: choice(deepCheck, saved ? saved.deep : undefined),
            researchModel: researchModelSelect ? researchModelSelect.value : undefined,
            modelEpoch,
            researchEpoch,
            deepEpoch,
          })
        );
      } catch (error) {
        /* storage unavailable: settings just don't persist */
      }
    };
    if (migratedModel) save();
    modelSelect.addEventListener("change", save);
    researchCheck.addEventListener("change", save);
    if (deepCheck) deepCheck.addEventListener("change", save);
    if (researchModelSelect) researchModelSelect.addEventListener("change", save);
  })();
});
