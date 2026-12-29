(() => {
  "use strict";

  const POLL_INTERVAL_MS = 5000;
  const RECHECK_POLL_MS = 600;
  const FETCH_TIMEOUT_MS = 4000;
  const UNCONFIRMED_AFTER_MS = 15000;

  const $ = (id) => document.getElementById(id);

  const els = {
    signin: $("signin"),
    signinForm: $("signin-form"),
    tokenInput: $("token-input"),
    toggleToken: $("toggle-token"),
    tokenError: $("token-error"),
    signinSubmit: $("signin-submit"),
    signinFooter: $("signin-footer"),

    app: $("app"),
    scopeSelect: $("scope-select"),
    freshnessText: $("freshness-text"),
    refreshBtn: $("refresh-btn"),
    signoutDesktop: $("signout-desktop"),
    signoutMobile: $("signout-mobile"),

    verdict: $("verdict"),
    verdictIcon: $("verdict-icon"),
    verdictHeading: $("verdict-heading"),
    verdictSummary: $("verdict-summary"),
    verdictCounts: $("verdict-counts"),
    countCurrent: $("count-current"),
    countProblems: $("count-problems"),
    countGaps: $("count-gaps"),
    coverageNote: $("coverage-note"),
    staleDataLabel: $("stale-data-label"),

    attention: $("attention"),
    problems: $("problems"),
    problemsHeading: $("problems-heading"),
    problemsList: $("problems-list"),
    gaps: $("gaps"),
    gapsHeading: $("gaps-heading"),
    gapsOverlapNote: $("gaps-overlap-note"),
    gapsList: $("gaps-list"),

    checks: $("checks"),
    checksHeading: $("checks-heading"),
    checksEmpty: $("checks-empty"),
    checksTableWrap: $("checks-table-wrap"),
    checksTbody: $("checks-tbody"),
    tzNote: $("tz-note"),

    rechecks: $("rechecks"),
    rechecksHeading: $("rechecks-heading"),
    recheckFeedback: $("recheck-feedback"),
    rechecksEmpty: $("rechecks-empty"),
    rechecksTableWrap: $("rechecks-table-wrap"),
    rechecksTbody: $("rechecks-tbody"),

    unmonitored: $("unmonitored"),
    unmonitoredSummary: $("unmonitored-summary"),
    unmonitoredLead: $("unmonitored-lead"),
    unmonitoredTableWrap: $("unmonitored-table-wrap"),
    unmonitoredTbody: $("unmonitored-tbody"),
    unmonitoredEmpty: $("unmonitored-empty"),

    liveStatus: $("live-status"),
  };

  const state = {
    authenticated: false,
    canRecheck: true,
    selectedScope: readScopeFromURL(),
    data: null,
    rechecks: [],
    rechecksSignature: "",
    pendingRechecks: new Set(),
    lastSignature: "",
    lastSuccessAt: 0,
    serverOffsetMs: 0,
    pollFailed: false,
    isFetching: false,
    abortController: null,
    pollTimer: null,
    recheckPollTimer: null,
    expiryTimer: null,
    tickTimer: null,
    lastAnnouncement: "",
    focusVerdictNext: false,
  };

  function isLoopbackHostname(hostname) {
    return hostname === "localhost" || hostname === "127.0.0.1" || hostname === "::1" || hostname === "[::1]";
  }

  function readScopeFromURL() {
    const params = new URLSearchParams(window.location.search);
    return params.get("scope") || "";
  }

  function writeScopeToURL(scopeId, replace) {
    const url = new URL(window.location.href);
    if (scopeId) {
      url.searchParams.set("scope", scopeId);
    } else {
      url.searchParams.delete("scope");
    }
    if (replace) {
      window.history.replaceState({ scope: scopeId }, "", url);
    } else {
      window.history.pushState({ scope: scopeId }, "", url);
    }
  }

  function serverNowMs() {
    if (state.lastSuccessAt === 0) {
      return Date.now();
    }
    return Date.now() + state.serverOffsetMs;
  }

  function formatDuration(ms) {
    const sec = Math.max(0, Math.floor(ms / 1000));
    if (sec < 60) return `${sec}s`;
    const min = Math.floor(sec / 60);
    if (min < 60) return `${min}m`;
    const hr = Math.floor(min / 60);
    if (hr < 24) return `${hr}h`;
    const day = Math.floor(hr / 24);
    return `${day}d`;
  }

  function formatLocalTime(iso) {
    const d = new Date(iso);
    const now = new Date(serverNowMs());
    const sameDay =
      d.getFullYear() === now.getFullYear() &&
      d.getMonth() === now.getMonth() &&
      d.getDate() === now.getDate();
    const timePart = d.toLocaleTimeString([], { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
    if (sameDay) {
      return timePart;
    }
    const datePart = d.toLocaleDateString([], { day: "numeric", month: "short", year: "numeric" });
    return `${datePart}, ${timePart}`;
  }

  function makeTimeEl(iso, mode) {
    const t = document.createElement("time");
    t.dateTime = iso;
    t.title = new Date(iso).toISOString();
    t.dataset.iso = iso;
    t.dataset.mode = mode;
    updateTimeEl(t);
    return t;
  }

  function updateTimeEl(t) {
    const iso = t.dataset.iso;
    if (!iso) return;
    const ms = Date.parse(iso);
    const now = serverNowMs();
    const mode = t.dataset.mode;
    const local = formatLocalTime(iso);
    if (mode === "ago-with-abs") {
      t.textContent = `${formatDuration(now - ms)} ago · ${local}`;
    } else if (mode === "ago") {
      t.textContent = `${formatDuration(now - ms)} ago`;
    } else if (mode === "abs") {
      t.textContent = local;
    } else if (mode === "until") {
      if (ms > now) {
        t.textContent = `in ${formatDuration(ms - now)}`;
        t.classList.remove("expired-text");
      } else {
        t.textContent = `Expired ${formatDuration(now - ms)} ago`;
        t.classList.add("expired-text");
      }
    }
  }

  function createIcon(kind, size) {
    const ns = "http://www.w3.org/2000/svg";
    const svg = document.createElementNS(ns, "svg");
    svg.setAttribute("viewBox", "0 0 16 16");
    svg.setAttribute("width", String(size));
    svg.setAttribute("height", String(size));
    svg.setAttribute("fill", "none");
    svg.setAttribute("stroke", "currentColor");
    svg.setAttribute("stroke-width", "1.75");
    svg.setAttribute("stroke-linecap", "round");
    svg.setAttribute("stroke-linejoin", "round");
    svg.setAttribute("aria-hidden", "true");

    const add = (tag, attrs) => {
      const el = document.createElementNS(ns, tag);
      for (const [k, v] of Object.entries(attrs)) {
        el.setAttribute(k, v);
      }
      svg.appendChild(el);
    };

    if (kind === "ok") {
      add("circle", { cx: "8", cy: "8", r: "6.5" });
      add("path", { d: "M5.2 8.2l1.9 1.9 3.7-4" });
    } else if (kind === "problem") {
      add("circle", { cx: "8", cy: "8", r: "6.5" });
      add("path", { d: "M5.5 5.5l5 5M10.5 5.5l-5 5" });
    } else if (kind === "stale") {
      add("circle", { cx: "8", cy: "8", r: "6.5" });
      add("path", { d: "M8 4.5V8l2.5 1.5" });
    } else if (kind === "unreachable") {
      add("path", { d: "M6.5 9.5l3-3" });
      add("path", { d: "M9.5 6.5l1.5-1.5a2.1 2.1 0 113 3L12.5 9.5" });
      add("path", { d: "M6.5 9.5L5 11a2.1 2.1 0 11-3-3l1.5-1.5" });
      add("path", { d: "M4 4l1.5 1.5M10.5 10.5L12 12" });
    } else {
      add("circle", { cx: "8", cy: "8", r: "6.5", "stroke-dasharray": "3 2.5" });
    }
    return svg;
  }

  function makeBadge(kind, label) {
    const span = document.createElement("span");
    const cls =
      kind === "ok"
        ? "badge-ok"
        : kind === "problem"
        ? "badge-problem"
        : kind === "stale" || kind === "unreachable"
        ? "badge-gap"
        : "badge-none";
    span.className = `badge ${cls}`;
    span.appendChild(createIcon(kind, 14));
    span.appendChild(document.createTextNode(label));
    return span;
  }

  function checkBadges(ch) {
    const badges = [];
    if (ch.problem) {
      badges.push(makeBadge("problem", "Problem"));
    }
    if (ch.gap === "stale") {
      badges.push(makeBadge("stale", "Stale"));
    } else if (ch.gap === "future") {
      badges.push(makeBadge("stale", "Clock skew"));
    } else if (ch.gap === "unreachable") {
      badges.push(makeBadge("unreachable", "Unreachable"));
    } else if (ch.gap === "never_observed") {
      badges.push(makeBadge("none", "Never observed"));
    } else if (!ch.problem && ch.latest && ch.latest.outcome === "ok") {
      badges.push(makeBadge("ok", "OK"));
    }
    return badges;
  }

  function explainOutcome(outcome, httpStatus) {
    switch (outcome) {
      case "ok":
        return "Response matched";
      case "unexpected_status":
        return httpStatus ? `Expected HTTP 200, got ${httpStatus}` : "Unexpected HTTP status";
      case "unexpected_body":
        return "Response body did not match";
      case "body_too_large":
        return "Response exceeded the 64 KiB limit";
      case "timeout":
        return "No complete response before the timeout";
      case "disallowed_address":
        return "Resolved target address is not allowed";
      case "read_error":
        return "Could not read from the source";
      default:
        return "No result recorded yet";
    }
  }

  function checkIdentityKey(ch) {
    const t = ch.target;
    return `${t.service}/${t.check}/${t.host}/${t.installation}`;
  }

  function checkSortRank(ch) {
    if (ch.problem) return 0;
    if (ch.gap) return 1;
    return 2;
  }

  function gapSortRank(ch) {
    if (ch.gap === "never_observed") return 0;
    if (ch.gap === "unreachable") return 1;
    return 2;
  }

  function verdictHeadingText(verdict) {
    switch (verdict) {
      case "healthy":
        return "Healthy";
      case "degraded":
        return "Degraded";
      case "incomplete":
        return "Incomplete";
      case "empty":
        return "Nothing to verify";
      default:
        return "Status unknown";
    }
  }

  function verdictSummaryText(data) {
    const c = data.counts;
    const name = data.scope.label;
    switch (data.verdict) {
      case "healthy":
        return c.required === 1
          ? `The 1 required check in ${name} is current and OK.`
          : `All ${c.required} required checks in ${name} are current and OK.`;
      case "degraded": {
        const p = `${c.problems} open ${c.problems === 1 ? "problem" : "problems"}`;
        if (c.gaps > 0) {
          const g = `${c.gaps} ${c.gaps === 1 ? "gap" : "gaps"}`;
          return `${p} and ${g} in ${name}.`;
        }
        return `${p} in ${name}.`;
      }
      case "incomplete":
        return `No open problems are recorded, but ${c.gaps} of ${c.required} checks ${c.gaps === 1 ? "has" : "have"} no current result.`;
      case "empty":
        return `${name} has no required checks, so its health is unknown.`;
      default:
        return `Unable to determine health for ${name}.`;
    }
  }

  function setVerdictBanner(variant, iconKind, heading, summary) {
    els.verdict.className = `verdict verdict-${variant}`;
    els.verdictIcon.replaceChildren(createIcon(iconKind, 24));
    els.verdictHeading.textContent = heading;
    els.verdictSummary.textContent = summary;
  }

  function announceIfChanged(text) {
    if (text && text !== state.lastAnnouncement) {
      state.lastAnnouncement = text;
      els.liveStatus.textContent = text;
    }
  }

  function clearStatusDOM(keepScopes) {
    state.data = null;
    state.lastSignature = "";
    state.lastSuccessAt = 0;
    state.pollFailed = false;
    if (!keepScopes) {
      els.scopeSelect.replaceChildren();
      delete els.scopeSelect.dataset.sig;
    }
    els.verdictCounts.hidden = true;
    els.coverageNote.hidden = true;
    els.staleDataLabel.hidden = true;
    els.attention.hidden = true;
    els.problems.hidden = true;
    els.problemsList.replaceChildren();
    els.gaps.hidden = true;
    els.gapsList.replaceChildren();
    els.checks.hidden = true;
    els.checksTbody.replaceChildren();
    els.rechecks.hidden = true;
    els.rechecksTbody.replaceChildren();
    els.recheckFeedback.hidden = true;
    els.recheckFeedback.textContent = "";
    state.rechecks = [];
    state.rechecksSignature = "";
    state.pendingRechecks.clear();
    els.unmonitored.hidden = true;
    els.unmonitoredTbody.replaceChildren();
  }

  function stopTimers() {
    if (state.abortController) {
      state.abortController.abort();
      state.abortController = null;
    }
    clearTimeout(state.pollTimer);
    clearTimeout(state.recheckPollTimer);
    clearTimeout(state.expiryTimer);
    clearInterval(state.tickTimer);
    state.pollTimer = null;
    state.recheckPollTimer = null;
    state.expiryTimer = null;
    state.tickTimer = null;
  }

  function showSignIn(message) {
    stopTimers();
    clearStatusDOM();
    state.authenticated = false;
    els.app.hidden = true;
    els.signin.hidden = false;
    document.title = "Sign in · Khnum";
    const host = window.location.host;
    els.signinFooter.textContent = isLoopbackHostname(window.location.hostname)
      ? `Local panel · ${host}`
      : `Connected to ${host}`;
    if (message) {
      setTokenError(message);
    } else {
      clearTokenError();
    }
    els.tokenInput.focus();
  }

  function showApp() {
    state.authenticated = true;
    els.signin.hidden = true;
    els.app.hidden = false;
    if (!state.tickTimer) {
      state.tickTimer = setInterval(onSecondTick, 1000);
    }
  }

  function setTokenError(msg) {
    els.tokenError.textContent = msg;
    els.tokenError.hidden = false;
    els.tokenInput.setAttribute("aria-invalid", "true");
  }

  function clearTokenError() {
    els.tokenError.textContent = "";
    els.tokenError.hidden = true;
    els.tokenInput.removeAttribute("aria-invalid");
  }

  function isViewUnconfirmed() {
    if (!state.data || state.lastSuccessAt === 0) return false;
    if (Date.now() - state.lastSuccessAt > UNCONFIRMED_AFTER_MS) {
      return true;
    }
    const now = serverNowMs();
    for (const ch of state.data.checks) {
      if (!ch.gap && ch.latest && ch.latest.valid_until) {
        if (Date.parse(ch.latest.valid_until) <= now && state.pollFailed) {
          return true;
        }
      }
    }
    return false;
  }

  function renderUnconfirmedState() {
    if (!state.data) return;
    const age = formatDuration(Date.now() - state.lastSuccessAt);
    const prev = verdictHeadingText(state.data.verdict);
    setVerdictBanner(
      "none",
      "none",
      "Status unconfirmed",
      `Can't confirm the current state. Last update was ${age} ago: ${prev}.`
    );
    els.staleDataLabel.hidden = false;
    document.title = `Unconfirmed · ${state.data.scope.label} · Khnum`;
    announceIfChanged(`Status unconfirmed for ${state.data.scope.label}.`);
  }

  function updateFreshnessLabel() {
    if (state.lastSuccessAt === 0) {
      els.freshnessText.textContent = state.pollFailed ? "Update failed" : "Loading…";
      return;
    }
    const age = formatDuration(Date.now() - state.lastSuccessAt);
    if (state.pollFailed) {
      els.freshnessText.textContent = isViewUnconfirmed()
        ? `Unconfirmed · updated ${age} ago`
        : "Update failed. Retrying…";
    } else {
      els.freshnessText.textContent = `Updated ${age} ago`;
    }
  }

  function onSecondTick() {
    if (!state.authenticated) return;
    updateFreshnessLabel();
    const timeEls = els.app.querySelectorAll("time[data-iso]");
    for (const t of timeEls) {
      updateTimeEl(t);
    }
    if (state.data && isViewUnconfirmed()) {
      renderUnconfirmedState();
    }
  }

  function renderScopes(scopes, activeId) {
    const sig = scopes.map((s) => `${s.id}:${s.label}:${s.required}`).join("|");
    if (els.scopeSelect.dataset.sig !== sig) {
      els.scopeSelect.replaceChildren();
      for (const s of scopes) {
        const opt = document.createElement("option");
        opt.value = s.id;
        opt.textContent = `${s.label} (${s.required})`;
        els.scopeSelect.appendChild(opt);
      }
      els.scopeSelect.dataset.sig = sig;
    }
    if (activeId) {
      els.scopeSelect.value = activeId;
    }
  }

  function renderCoverageNote(c) {
    els.coverageNote.replaceChildren();
    if (c.required === 0) {
      els.coverageNote.appendChild(document.createTextNode("This scope has no required checks. "));
    } else {
      const noun = c.required === 1 ? "required check" : "required checks";
      els.coverageNote.appendChild(document.createTextNode(`Covers only the ${c.required} ${noun} in this scope. `));
    }
    if (c.unmonitored === 0) {
      els.coverageNote.appendChild(document.createTextNode("No unmonitored items are declared."));
    } else {
      const link = document.createElement("a");
      link.href = "#unmonitored";
      link.textContent = `${c.unmonitored} ${c.unmonitored === 1 ? "item is" : "items are"} not monitored.`;
      els.coverageNote.appendChild(link);
    }
    els.coverageNote.hidden = false;
  }

  function renderAttention(data) {
    const problems = data.checks
      .filter((ch) => Boolean(ch.problem))
      .sort((a, b) => Date.parse(a.problem.opened_at) - Date.parse(b.problem.opened_at));

    const allGaps = data.checks.filter((ch) => Boolean(ch.gap));
    const overlapCount = allGaps.filter((ch) => Boolean(ch.problem)).length;
    const gapOnly = allGaps
      .filter((ch) => !ch.problem)
      .sort((a, b) => gapSortRank(a) - gapSortRank(b) || checkIdentityKey(a).localeCompare(checkIdentityKey(b)));

    if (problems.length === 0 && allGaps.length === 0) {
      els.attention.hidden = true;
      return;
    }

    els.attention.hidden = false;

    if (problems.length > 0) {
      els.problems.hidden = false;
      els.problemsHeading.textContent = `Open problems (${problems.length})`;
      els.problemsList.replaceChildren(...problems.map(buildProblemRow));
    } else {
      els.problems.hidden = true;
      els.problemsList.replaceChildren();
    }

    if (allGaps.length > 0) {
      els.gaps.hidden = false;
      els.gapsHeading.textContent = `Gaps (${allGaps.length})`;
      if (overlapCount > 0) {
        els.gapsOverlapNote.textContent =
          overlapCount === 1
            ? "1 of these gaps is listed above under Open problems."
            : `${overlapCount} of these gaps are listed above under Open problems.`;
        els.gapsOverlapNote.hidden = false;
      } else {
        els.gapsOverlapNote.hidden = true;
      }
      els.gapsList.replaceChildren(...gapOnly.map(buildGapRow));
      els.gapsList.hidden = gapOnly.length === 0;
    } else {
      els.gaps.hidden = true;
      els.gapsList.replaceChildren();
    }
  }

  function buildProblemRow(ch) {
    const li = document.createElement("li");
    li.className = "attention-row";

    const idDiv = document.createElement("div");
    idDiv.className = "attention-id";
    const primary = document.createElement("div");
    primary.className = "check-primary";
    primary.textContent = `${ch.target.service} / ${ch.target.check}`;
    const secondary = document.createElement("div");
    secondary.className = "check-secondary";
    secondary.textContent = `${ch.target.host} · ${ch.target.installation}`;
    idDiv.append(primary, secondary);

    const actions = document.createElement("div");
    actions.className = "attention-actions";
    const badges = document.createElement("div");
    badges.className = "badge-group";
    badges.append(...checkBadges(ch));
    actions.append(badges, makeRecheckButton(ch.id));

    const details = document.createElement("div");
    details.className = "attention-details";

    const reasonLine = document.createElement("div");
    reasonLine.textContent = explainOutcome(ch.problem.outcome, ch.problem.http_status);
    const code = document.createElement("span");
    code.className = "outcome-code";
    code.textContent = ch.problem.outcome;
    reasonLine.appendChild(code);
    details.appendChild(reasonLine);

    const metaLine = document.createElement("div");
    metaLine.className = "attention-meta";
    metaLine.appendChild(document.createTextNode("Opened "));
    metaLine.appendChild(makeTimeEl(ch.problem.opened_at, "ago-with-abs"));
    if (ch.last_confirmed) {
      metaLine.appendChild(document.createTextNode(" · Last confirmed "));
      metaLine.appendChild(document.createTextNode(ch.last_confirmed.outcome === "ok" ? "OK " : "failing "));
      metaLine.appendChild(makeTimeEl(ch.last_confirmed.measured_at, "ago-with-abs"));
    }
    details.appendChild(metaLine);

    if (ch.gap === "unreachable" && ch.latest) {
      const unk = document.createElement("div");
      unk.className = "attention-unknown";
      const verb = ch.latest.outcome === "timeout" ? "timed out" : "failed to read";
      unk.appendChild(document.createTextNode(`Current state unknown: the latest attempt ${verb} `));
      unk.appendChild(makeTimeEl(ch.latest.measured_at, "ago"));
      if (ch.last_confirmed) {
        const statusText = ch.last_confirmed.http_status ? ` with HTTP ${ch.last_confirmed.http_status}` : "";
        unk.appendChild(document.createTextNode(`. Last confirmed failing `));
        unk.appendChild(makeTimeEl(ch.last_confirmed.measured_at, "ago"));
        unk.appendChild(document.createTextNode(`${statusText}.`));
      } else {
        unk.appendChild(document.createTextNode("."));
      }
      details.appendChild(unk);
    } else if (ch.gap === "stale" && ch.latest) {
      const unk = document.createElement("div");
      unk.className = "attention-unknown";
      unk.appendChild(document.createTextNode("Latest result expired: "));
      unk.appendChild(makeTimeEl(ch.latest.valid_until, "until"));
      details.appendChild(unk);
    }

    li.append(idDiv, actions, details);
    return li;
  }

  function buildGapRow(ch) {
    const li = document.createElement("li");
    li.className = "attention-row";

    const idDiv = document.createElement("div");
    idDiv.className = "attention-id";
    const primary = document.createElement("div");
    primary.className = "check-primary";
    primary.textContent = `${ch.target.service} / ${ch.target.check}`;
    const secondary = document.createElement("div");
    secondary.className = "check-secondary";
    secondary.textContent = `${ch.target.host} · ${ch.target.installation}`;
    idDiv.append(primary, secondary);

    const actions = document.createElement("div");
    actions.className = "attention-actions";
    const badges = document.createElement("div");
    badges.className = "badge-group";
    badges.append(...checkBadges(ch));
    actions.append(badges, makeRecheckButton(ch.id));

    const details = document.createElement("div");
    details.className = "attention-details";

    const reasonLine = document.createElement("div");
    if (!ch.latest) {
      reasonLine.textContent = "No result recorded yet";
    } else if (ch.gap === "stale") {
      reasonLine.textContent = "Latest result has expired";
    } else if (ch.gap === "future") {
      reasonLine.textContent = "Measurement timestamp is in the future";
    } else {
      reasonLine.textContent = explainOutcome(ch.latest.outcome, ch.latest.http_status);
      const code = document.createElement("span");
      code.className = "outcome-code";
      code.textContent = ch.latest.outcome;
      reasonLine.appendChild(code);
    }
    details.appendChild(reasonLine);

    const metaLine = document.createElement("div");
    metaLine.className = "attention-meta";
    metaLine.appendChild(document.createTextNode("Last observed "));
    if (ch.latest) {
      metaLine.appendChild(makeTimeEl(ch.latest.measured_at, "ago-with-abs"));
    } else {
      metaLine.appendChild(document.createTextNode("Never"));
    }
    metaLine.appendChild(document.createTextNode(" · Last confirmed "));
    if (ch.last_confirmed) {
      metaLine.appendChild(document.createTextNode(ch.last_confirmed.outcome === "ok" ? "OK " : "failing "));
      metaLine.appendChild(makeTimeEl(ch.last_confirmed.measured_at, "ago-with-abs"));
    } else {
      metaLine.appendChild(document.createTextNode("Never"));
    }
    details.appendChild(metaLine);

    if (ch.latest && ch.latest.valid_until) {
      const expLine = document.createElement("div");
      expLine.className = "attention-meta";
      expLine.appendChild(document.createTextNode("Validity: "));
      expLine.appendChild(makeTimeEl(ch.latest.valid_until, "until"));
      details.appendChild(expLine);
    }

    li.append(idDiv, actions, details);
    return li;
  }

  function renderChecksTable(data) {
    els.checks.hidden = false;
    els.checksHeading.textContent = `Required checks (${data.counts.required})`;

    if (data.checks.length === 0) {
      els.checksEmpty.hidden = false;
      els.checksTableWrap.hidden = true;
      els.checksTbody.replaceChildren();
    } else {
      els.checksEmpty.hidden = true;
      els.checksTableWrap.hidden = false;
      const sorted = [...data.checks].sort(
        (a, b) => checkSortRank(a) - checkSortRank(b) || checkIdentityKey(a).localeCompare(checkIdentityKey(b))
      );
      els.checksTbody.replaceChildren(...sorted.map(buildCheckTableRow));
    }

    const tz = Intl.DateTimeFormat().resolvedOptions().timeZone || "local time";
    els.tzNote.textContent = `Times shown in ${tz}. Hover any timestamp for UTC.`;
  }

  function buildCheckTableRow(ch) {
    const tr = document.createElement("tr");
    tr.setAttribute("role", "row");

    // 1. Check
    const tdCheck = document.createElement("td");
    tdCheck.setAttribute("role", "rowheader");
    tdCheck.dataset.label = "Check";
    const p1 = document.createElement("span");
    p1.className = "cell-line check-primary";
    p1.textContent = `${ch.target.service} / ${ch.target.check}`;
    const p2 = document.createElement("span");
    p2.className = "cell-sub check-secondary";
    p2.textContent = `${ch.target.host} · ${ch.target.installation}`;
    tdCheck.append(p1, p2);

    // 2. Status
    const tdStatus = document.createElement("td");
    tdStatus.setAttribute("role", "cell");
    tdStatus.dataset.label = "Status";
    const bg = document.createElement("div");
    bg.className = "badge-group";
    bg.append(...checkBadges(ch));
    tdStatus.appendChild(bg);

    // 3. Latest attempt
    const tdLatest = document.createElement("td");
    tdLatest.setAttribute("role", "cell");
    tdLatest.dataset.label = "Latest attempt";
    if (!ch.latest) {
      const l1 = document.createElement("span");
      l1.className = "cell-line muted";
      l1.textContent = "No result recorded yet";
      tdLatest.appendChild(l1);
    } else {
      const l1 = document.createElement("span");
      l1.className = "cell-line";
      l1.textContent = explainOutcome(ch.latest.outcome, ch.latest.http_status);
      const l2 = document.createElement("span");
      l2.className = "cell-sub mono";
      l2.textContent = ch.latest.http_status ? `HTTP ${ch.latest.http_status} · ${ch.latest.outcome}` : `No HTTP status · ${ch.latest.outcome}`;
      const l3 = document.createElement("span");
      l3.className = "cell-sub";
      l3.appendChild(makeTimeEl(ch.latest.measured_at, "ago-with-abs"));
      tdLatest.append(l1, l2, l3);
    }

    // 4. Valid until
    const tdValid = document.createElement("td");
    tdValid.setAttribute("role", "cell");
    tdValid.dataset.label = "Valid until";
    if (!ch.latest || !ch.latest.valid_until) {
      const v1 = document.createElement("span");
      v1.className = "cell-line muted";
      v1.textContent = "Never";
      tdValid.appendChild(v1);
    } else {
      const v1 = document.createElement("span");
      v1.className = "cell-line";
      v1.appendChild(makeTimeEl(ch.latest.valid_until, "abs"));
      const v2 = document.createElement("span");
      v2.className = "cell-sub";
      v2.appendChild(makeTimeEl(ch.latest.valid_until, "until"));
      tdValid.append(v1, v2);
    }

    // 5. Last confirmed
    const tdConf = document.createElement("td");
    tdConf.setAttribute("role", "cell");
    tdConf.dataset.label = "Last confirmed";
    if (!ch.last_confirmed) {
      const c1 = document.createElement("span");
      c1.className = "cell-line muted";
      c1.textContent = "Never";
      tdConf.appendChild(c1);
    } else {
      const c1 = document.createElement("span");
      c1.className = "cell-line";
      const statusPart = ch.last_confirmed.http_status ? ` (HTTP ${ch.last_confirmed.http_status})` : "";
      c1.textContent = (ch.last_confirmed.outcome === "ok" ? "OK" : "Failing") + statusPart;
      const c2 = document.createElement("span");
      c2.className = "cell-sub";
      c2.appendChild(makeTimeEl(ch.last_confirmed.measured_at, "ago-with-abs"));
      tdConf.append(c1, c2);
    }

    // 6. Action
    const tdAction = document.createElement("td");
    tdAction.setAttribute("role", "cell");
    tdAction.dataset.label = "Action";
    tdAction.appendChild(makeRecheckButton(ch.id));

    tr.append(tdCheck, tdStatus, tdLatest, tdValid, tdConf, tdAction);
    return tr;
  }

  function isCheckRunning(checkId) {
    if (state.pendingRechecks.has(checkId)) return true;
    return state.rechecks.some((op) => op.check_id === checkId && op.status === "running");
  }

  function makeRecheckButton(checkId) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "btn btn-secondary btn-sm recheck-btn";
    btn.dataset.checkId = checkId;
    applyRecheckButtonState(btn, checkId);
    btn.addEventListener("click", () => triggerRecheck(checkId));
    return btn;
  }

  function applyRecheckButtonState(btn, checkId) {
    if (!state.canRecheck) {
      btn.disabled = true;
      btn.textContent = "Recheck";
      btn.title = "Read-only session cannot trigger rechecks.";
      return;
    }
    const running = isCheckRunning(checkId);
    btn.disabled = running;
    btn.textContent = running ? "Rechecking…" : "Recheck";
    btn.title = running
      ? "A fresh measurement is already running for this check."
      : "Run a fresh on-demand measurement for this check.";
  }

  function syncRecheckButtons() {
    const buttons = els.app.querySelectorAll("button.recheck-btn[data-check-id]");
    for (const btn of buttons) {
      applyRecheckButtonState(btn, btn.dataset.checkId);
    }
  }

  function setRecheckFeedback(msg, isError) {
    if (!msg) {
      els.recheckFeedback.hidden = true;
      els.recheckFeedback.textContent = "";
      els.recheckFeedback.classList.remove("is-error");
      return;
    }
    els.recheckFeedback.textContent = msg;
    els.recheckFeedback.classList.toggle("is-error", Boolean(isError));
    els.recheckFeedback.hidden = false;
  }

  function opBadge(op) {
    if (op.status === "running") {
      return makeBadge("stale", "Running");
    }
    if (op.status === "interrupted") {
      return makeBadge("none", "Interrupted");
    }
    if (op.outcome === "ok") {
      return makeBadge("ok", "OK");
    }
    if (["unexpected_status", "unexpected_body", "body_too_large"].includes(op.outcome)) {
      return makeBadge("problem", "Problem");
    }
    return makeBadge("unreachable", "Unreachable");
  }

  function renderRechecks(ops) {
    state.rechecks = Array.isArray(ops) ? ops : [];
    els.rechecks.hidden = false;
    els.rechecksHeading.textContent = `Recent rechecks (${state.rechecks.length})`;
    syncRecheckButtons();

    const sig = JSON.stringify(state.rechecks);
    if (sig === state.rechecksSignature) {
      return;
    }
    state.rechecksSignature = sig;

    if (state.rechecks.length === 0) {
      els.rechecksEmpty.hidden = false;
      els.rechecksTableWrap.hidden = true;
      els.rechecksTbody.replaceChildren();
      return;
    }

    els.rechecksEmpty.hidden = true;
    els.rechecksTableWrap.hidden = false;
    els.rechecksTbody.replaceChildren(...state.rechecks.map(buildRecheckRow));
  }

  function buildRecheckRow(op) {
    const tr = document.createElement("tr");
    tr.setAttribute("role", "row");

    // 1. Check
    const tdCheck = document.createElement("td");
    tdCheck.setAttribute("role", "rowheader");
    tdCheck.dataset.label = "Check";
    const p1 = document.createElement("span");
    p1.className = "cell-line check-primary";
    p1.textContent = `${op.target.service} / ${op.target.check}`;
    const p2 = document.createElement("span");
    p2.className = "cell-sub check-secondary";
    p2.textContent = `${op.target.host} · ${op.target.installation}`;
    tdCheck.append(p1, p2);

    // 2. Status
    const tdStatus = document.createElement("td");
    tdStatus.setAttribute("role", "cell");
    tdStatus.dataset.label = "Status";
    const bg = document.createElement("div");
    bg.className = "badge-group";
    bg.appendChild(opBadge(op));
    tdStatus.appendChild(bg);

    // 3. Result
    const tdResult = document.createElement("td");
    tdResult.setAttribute("role", "cell");
    tdResult.dataset.label = "Result";
    if (op.status === "running") {
      const r1 = document.createElement("span");
      r1.className = "cell-line muted";
      r1.textContent = "Fresh measurement in progress…";
      tdResult.appendChild(r1);
    } else if (op.status === "interrupted") {
      const r1 = document.createElement("span");
      r1.className = "cell-line muted";
      r1.textContent = "Interrupted before completion";
      tdResult.appendChild(r1);
    } else {
      const r1 = document.createElement("span");
      r1.className = "cell-line";
      r1.textContent = explainOutcome(op.outcome, op.http_status);
      const r2 = document.createElement("span");
      r2.className = "cell-sub mono";
      r2.textContent = op.http_status ? `HTTP ${op.http_status} · ${op.outcome}` : `No HTTP status · ${op.outcome}`;
      tdResult.append(r1, r2);
      if (op.fields && Object.keys(op.fields).length > 0) {
        const r3 = document.createElement("span");
        r3.className = "cell-sub mono";
        r3.textContent = Object.entries(op.fields)
          .sort(([a], [b]) => a.localeCompare(b))
          .map(([k, v]) => `${k}=${v}`)
          .join(" · ");
        tdResult.appendChild(r3);
      }
    }

    // 4. Source & initiator
    const tdSource = document.createElement("td");
    tdSource.setAttribute("role", "cell");
    tdSource.dataset.label = "Source & initiator";
    const s1 = document.createElement("span");
    s1.className = "cell-line mono";
    s1.textContent = op.source;
    const s2 = document.createElement("span");
    s2.className = "cell-sub";
    s2.textContent = `Initiator: ${op.initiator}`;
    tdSource.append(s1, s2);

    // 5. Time
    const tdTime = document.createElement("td");
    tdTime.setAttribute("role", "cell");
    tdTime.dataset.label = "Time";
    if (op.measured_at) {
      const t1 = document.createElement("span");
      t1.className = "cell-line";
      t1.appendChild(makeTimeEl(op.measured_at, "ago-with-abs"));
      tdTime.appendChild(t1);
    }
    const t2 = document.createElement("span");
    t2.className = op.measured_at ? "cell-sub" : "cell-line";
    t2.appendChild(document.createTextNode("Requested "));
    t2.appendChild(makeTimeEl(op.requested_at, "ago-with-abs"));
    tdTime.appendChild(t2);

    tr.append(tdCheck, tdStatus, tdResult, tdSource, tdTime);
    return tr;
  }

  function scheduleRecheckPoll() {
    clearTimeout(state.recheckPollTimer);
    if (!state.authenticated) return;
    if (!state.rechecks.some((op) => op.status === "running")) {
      state.recheckPollTimer = null;
      return;
    }
    state.recheckPollTimer = setTimeout(async () => {
      const hadRunning = state.rechecks.some((op) => op.status === "running");
      await fetchRechecks();
      const stillRunning = state.rechecks.some((op) => op.status === "running");
      if (hadRunning && !stillRunning) {
        fetchOverview(false);
      } else if (stillRunning) {
        scheduleRecheckPoll();
      }
    }, RECHECK_POLL_MS);
  }

  async function fetchRechecks() {
    if (!state.authenticated) return;
    try {
      const res = await fetch("/api/rechecks?limit=20", {
        method: "GET",
        credentials: "same-origin",
        headers: { Accept: "application/json" },
      });
      if (res.status === 401) {
        showSignIn("Your session ended. Sign in again.");
        return;
      }
      if (!res.ok) return;
      const payload = await res.json();
      renderRechecks(payload.operations || []);
      scheduleRecheckPoll();
    } catch {
      // Overview polling already reports server connectivity issues.
    }
  }

  async function triggerRecheck(checkId) {
    if (!state.authenticated || !state.canRecheck) {
      setRecheckFeedback("This session does not have permission to run rechecks.", true);
      return;
    }
    if (state.pendingRechecks.has(checkId)) {
      return;
    }
    state.pendingRechecks.add(checkId);
    setRecheckFeedback("", false);
    syncRecheckButtons();

    try {
      const res = await fetch("/api/rechecks", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json", Accept: "application/json" },
        body: JSON.stringify({ check_id: checkId }),
      });
      if (res.status === 401) {
        showSignIn("Your session ended. Sign in again.");
        return;
      }
      const payload = await res.json().catch(() => ({}));
      if (!res.ok) {
        setRecheckFeedback(payload.error || `Recheck failed (HTTP ${res.status}).`, true);
        return;
      }
      if (payload.operation) {
        const merged = [payload.operation, ...state.rechecks.filter((op) => op.id !== payload.operation.id)].slice(0, 20);
        renderRechecks(merged);
        if (payload.deduplicated) {
          setRecheckFeedback(`Joined the active recheck for ${checkId}.`, false);
        } else {
          setRecheckFeedback(`Started a fresh measurement for ${checkId}.`, false);
        }
        announceIfChanged(`Recheck started for ${checkId}.`);
        scheduleRecheckPoll();
      }
    } catch {
      setRecheckFeedback("Could not reach Khnum to start a recheck.", true);
    } finally {
      state.pendingRechecks.delete(checkId);
      syncRecheckButtons();
    }
  }

  function renderUnmonitored(items) {
    els.unmonitored.hidden = false;
    els.unmonitoredSummary.textContent = `Not monitored (${items.length})`;
    if (items.length === 0) {
      els.unmonitoredLead.hidden = true;
      els.unmonitoredTableWrap.hidden = true;
      els.unmonitoredEmpty.hidden = false;
      els.unmonitoredTbody.replaceChildren();
      return;
    }
    els.unmonitoredLead.hidden = false;
    els.unmonitoredTableWrap.hidden = false;
    els.unmonitoredEmpty.hidden = true;
    const rows = items.map((item) => {
      const tr = document.createElement("tr");
      tr.setAttribute("role", "row");

      const tdHost = document.createElement("td");
      tdHost.setAttribute("role", "rowheader");
      tdHost.dataset.label = "Host";
      tdHost.className = "mono";
      tdHost.textContent = item.installation ? `${item.host} · ${item.installation}` : item.host;

      const tdSvc = document.createElement("td");
      tdSvc.setAttribute("role", "cell");
      tdSvc.dataset.label = "Service";
      tdSvc.className = "mono";
      tdSvc.textContent = item.service;

      const tdReason = document.createElement("td");
      tdReason.setAttribute("role", "cell");
      tdReason.dataset.label = "Reason";
      tdReason.textContent = item.reason;

      tr.append(tdHost, tdSvc, tdReason);
      return tr;
    });
    els.unmonitoredTbody.replaceChildren(...rows);
  }

  function renderOverview(data) {
    state.data = data;
    state.canRecheck = data.capabilities ? Boolean(data.capabilities.can_recheck) : true;
    state.selectedScope = data.scope.id;
    renderScopes(data.scopes, data.scope.id);

    const variant = ["healthy", "degraded", "incomplete", "empty"].includes(data.verdict) ? data.verdict : "none";
    const iconKind =
      variant === "healthy" ? "ok" : variant === "degraded" ? "problem" : variant === "incomplete" ? "stale" : "none";
    const heading = verdictHeadingText(variant);
    const summary = verdictSummaryText(data);

    setVerdictBanner(variant, iconKind, heading, summary);
    els.staleDataLabel.hidden = true;

    const c = data.counts;
    els.verdictCounts.hidden = false;
    els.countCurrent.textContent = `${c.current} / ${c.required}`;
    els.countCurrent.className = c.required === 0 ? "count-value count-none" : "count-value";

    els.countProblems.textContent = String(c.problems);
    els.countProblems.className = c.problems > 0 ? "count-value count-bad" : "count-value";

    els.countGaps.textContent = String(c.gaps);
    els.countGaps.className = c.gaps > 0 ? "count-value count-gap" : "count-value";

    renderCoverageNote(c);

    document.title = `${heading} · ${data.scope.label} · Khnum`;
    announceIfChanged(`${heading}: ${summary}`);

    const sig = JSON.stringify({
      scope: data.scope,
      verdict: data.verdict,
      counts: data.counts,
      checks: data.checks,
      unmonitored: data.unmonitored,
    });
    if (sig !== state.lastSignature) {
      state.lastSignature = sig;
      renderAttention(data);
      renderChecksTable(data);
      renderUnmonitored(data.unmonitored);
    }

    if (state.focusVerdictNext) {
      state.focusVerdictNext = false;
      els.verdictHeading.focus();
    }

    scheduleExpiryRefetch(data);
  }

  function scheduleExpiryRefetch(data) {
    clearTimeout(state.expiryTimer);
    state.expiryTimer = null;
    const now = serverNowMs();
    let earliest = Infinity;
    for (const ch of data.checks) {
      if (!ch.gap && ch.latest && ch.latest.valid_until) {
        const ms = Date.parse(ch.latest.valid_until);
        if (ms > now && ms < earliest) {
          earliest = ms;
        }
      }
    }
    if (Number.isFinite(earliest)) {
      const delay = Math.max(250, Math.min(earliest - now + 150, 60000));
      state.expiryTimer = setTimeout(() => {
        if (state.authenticated && !state.isFetching) {
          fetchOverview(false);
        }
      }, delay);
    }
  }

  function scheduleNextPoll() {
    clearTimeout(state.pollTimer);
    if (!state.authenticated) return;
    state.pollTimer = setTimeout(() => fetchOverview(false), POLL_INTERVAL_MS);
  }

  async function fetchOverview(isManual) {
    if (state.abortController) {
      state.abortController.abort();
    }
    clearTimeout(state.pollTimer);

    const requestedScope = state.selectedScope;
    const controller = new AbortController();
    state.abortController = controller;
    state.isFetching = true;
    const timeoutId = setTimeout(() => controller.abort(), FETCH_TIMEOUT_MS);

    if (isManual) {
      els.refreshBtn.disabled = true;
      els.refreshBtn.textContent = "Refreshing…";
    }

    try {
      const qs = requestedScope ? `?scope=${encodeURIComponent(requestedScope)}` : "";
      const res = await fetch(`/api/overview${qs}`, {
        method: "GET",
        credentials: "same-origin",
        headers: { Accept: "application/json" },
        signal: controller.signal,
      });

      if (controller !== state.abortController) return;

      if (res.status === 401) {
        const wasAuthed = state.authenticated;
        showSignIn(wasAuthed ? "Your session ended. Sign in again." : "");
        return;
      }

      if (res.status === 404) {
        showApp();
        state.pollFailed = false;
        state.data = null;
        state.lastSignature = "";
        setVerdictBanner(
          "none",
          "none",
          "Scope not found",
          `The scope "${requestedScope}" is not declared in this configuration.`
        );
        els.verdictCounts.hidden = true;
        els.coverageNote.hidden = true;
        els.attention.hidden = true;
        els.checks.hidden = true;
        els.unmonitored.hidden = true;
        document.title = "Scope not found · Khnum";
        return;
      }

      if (!res.ok) {
        throw new Error(`HTTP ${res.status}`);
      }

      const data = await res.json();
      if (controller !== state.abortController) return;
      if (requestedScope && data.scope && data.scope.id !== requestedScope) {
        return;
      }

      showApp();
      state.lastSuccessAt = Date.now();
      state.serverOffsetMs = Date.parse(data.generated_at) - state.lastSuccessAt;
      state.pollFailed = false;
      renderOverview(data);
      fetchRechecks();
      updateFreshnessLabel();
      scheduleNextPoll();
    } catch (err) {
      if (controller !== state.abortController) return;
      if (!state.authenticated) {
        showSignIn("Can't reach Khnum. Check that it is still running.");
        return;
      }
      state.pollFailed = true;
      updateFreshnessLabel();
      if (!state.data) {
        setVerdictBanner("none", "none", "Can't load status", "Check that Khnum is running and try Refresh view.");
        els.verdictCounts.hidden = true;
        els.coverageNote.hidden = true;
        announceIfChanged("Can't load status.");
      } else if (isViewUnconfirmed()) {
        renderUnconfirmedState();
      }
      scheduleNextPoll();
    } finally {
      clearTimeout(timeoutId);
      if (controller === state.abortController) {
        state.isFetching = false;
        if (isManual) {
          els.refreshBtn.disabled = false;
          els.refreshBtn.textContent = "Refresh view";
        }
      }
    }
  }

  function switchScope(newScopeId, pushHistory) {
    state.selectedScope = newScopeId;
    if (pushHistory) {
      writeScopeToURL(newScopeId, false);
    }
    const label =
      (els.scopeSelect.selectedOptions[0] && els.scopeSelect.selectedOptions[0].textContent) || newScopeId || "scope";
    clearStatusDOM(true);
    if (state.authenticated) {
      setVerdictBanner("none", "none", `Loading ${label}…`, "Fetching stored observations for the selected scope.");
      updateFreshnessLabel();
      fetchOverview(false);
    }
  }

  // Event listeners
  els.toggleToken.addEventListener("click", () => {
    const showing = els.tokenInput.type === "text";
    els.tokenInput.type = showing ? "password" : "text";
    els.toggleToken.textContent = showing ? "Show" : "Hide";
    els.toggleToken.setAttribute("aria-pressed", String(!showing));
    els.tokenInput.focus();
  });

  els.signinForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    const token = els.tokenInput.value.trim();
    if (!token) {
      setTokenError("Enter the session token.");
      els.tokenInput.focus();
      return;
    }
    clearTokenError();
    els.signinSubmit.disabled = true;
    els.signinSubmit.textContent = "Signing in…";

    try {
      const res = await fetch("/session", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json", Accept: "application/json" },
        body: JSON.stringify({ token }),
      });
      if (res.status === 401) {
        setTokenError("That token wasn't accepted. Use the token from the current Khnum process.");
        els.tokenInput.select();
        els.tokenInput.focus();
        return;
      }
      if (!res.ok) {
        throw new Error(`HTTP ${res.status}`);
      }
      els.tokenInput.value = "";
      els.tokenInput.type = "password";
      els.toggleToken.textContent = "Show";
      els.toggleToken.setAttribute("aria-pressed", "false");
      state.focusVerdictNext = true;
      showApp();
      setVerdictBanner("none", "none", "Loading…", "");
      await fetchOverview(false);
    } catch {
      setTokenError("Can't reach Khnum. Check that it is still running.");
      els.tokenInput.focus();
    } finally {
      els.signinSubmit.disabled = false;
      els.signinSubmit.textContent = "Sign in";
    }
  });

  async function handleSignOut() {
    stopTimers();
    clearStatusDOM();
    try {
      const res = await fetch("/session/logout", {
        method: "POST",
        credentials: "same-origin",
        headers: { Accept: "application/json" },
      });
      if (!res.ok) {
        showSignIn("Couldn't confirm sign-out. Try again.");
        return;
      }
      showSignIn("");
    } catch {
      showSignIn("Couldn't confirm sign-out. Try again.");
    }
  }

  els.signoutDesktop.addEventListener("click", handleSignOut);
  els.signoutMobile.addEventListener("click", handleSignOut);

  els.refreshBtn.addEventListener("click", () => {
    if (state.authenticated) {
      fetchOverview(true);
    }
  });

  els.scopeSelect.addEventListener("change", () => {
    switchScope(els.scopeSelect.value, true);
  });

  window.addEventListener("popstate", () => {
    const scopeId = readScopeFromURL();
    if (scopeId !== state.selectedScope && state.authenticated) {
      switchScope(scopeId, false);
    }
  });

  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible" && state.authenticated && !state.isFetching) {
      fetchOverview(false);
    }
  });

  // Boot
  fetchOverview(false);
})();
