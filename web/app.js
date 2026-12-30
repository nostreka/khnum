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
    countExpected: $("count-expected"),
    countExpectedItem: $("count-expected-item"),
    coverageNote: $("coverage-note"),
    staleDataLabel: $("stale-data-label"),

    attention: $("attention"),
    incidentsList: $("incidents-list"),
    outside: $("outside"),
    outsideList: $("outside-list"),
    expected: $("expected"),
    expectedList: $("expected-list"),

    browse: $("browse"),
    searchInput: $("search-input"),
    searchNote: $("search-note"),
    browseList: $("browse-list"),

    resource: $("resource"),
    resourceBack: $("resource-back"),
    resourceHeading: $("resource-heading"),
    resourceBadge: $("resource-badge"),
    resourceKind: $("resource-kind"),
    resourceBody: $("resource-body"),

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
    selectedResource: readResourceFromURL(),
    resources: new Map(),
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

  function readResourceFromURL() {
    return new URLSearchParams(window.location.search).get("resource") || "";
  }

  function viewURL(resourceId) {
    const url = new URL(window.location.pathname, window.location.origin);
    if (state.selectedScope) url.searchParams.set("scope", state.selectedScope);
    if (resourceId) url.searchParams.set("resource", resourceId);
    return url;
  }

  function writeScopeToURL(scopeId, replace) {
    const url = new URL(window.location.href);
    url.searchParams.delete("resource");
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
    if (ch.problem && (!ch.expected || ch.needs_attention)) {
      badges.push(makeBadge("problem", "Problem"));
    }
    if (ch.expected) {
      badges.push(makeBadge("none", ch.expected.kind === "sleep" ? "Asleep" : "Maintenance"));
    } else if (ch.gap === "stale") {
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
      case "gatus_failed":
        return "Gatus reported a failed check without a specific cause";
      case "gatus_missing_endpoint":
        return "Gatus endpoint is missing from the status feed";
      case "gatus_no_results":
        return "Gatus endpoint has no recorded results yet";
      case "gatus_invalid_result":
        return "Gatus returned an incomplete result";
      case "gatus_ambiguous_result":
        return "Gatus returned conflicting results at the same timestamp";
      default:
        return "No result recorded yet";
    }
  }

  function checkIdentityKey(ch) {
    const t = ch.target;
    return `${t.service}/${t.check}/${t.host}/${t.installation}`;
  }

  function checkSortRank(ch) {
    if (ch.needs_attention) return ch.problem ? 0 : 1;
    return ch.expected ? 2 : 3;
  }

  function verdictHeadingText(verdict) {
    switch (verdict) {
      case "healthy":
        return "Healthy";
      case "expected":
        return "Nothing needs attention";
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
      case "expected":
        return `${c.expected} of ${c.required} checks in ${name} ${c.expected === 1 ? "is" : "are"} expected to be unavailable. The rest are current and OK.`;
      case "degraded": {
        const p = `${c.problems} open ${c.problems === 1 ? "problem" : "problems"}`;
        if (c.gaps > 0) {
          const g = `${c.gaps} ${c.gaps === 1 ? "gap" : "gaps"}`;
          return `${p} and ${g} in ${name}.`;
        }
        return `${p} in ${name}.`;
      }
      case "incomplete":
        return `No open problems need attention, but ${c.gaps} of ${c.required} checks ${c.gaps === 1 ? "has" : "have"} no current result.`;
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
    els.incidentsList.replaceChildren();
    els.outside.hidden = true;
    els.outsideList.replaceChildren();
    els.expected.hidden = true;
    els.expectedList.replaceChildren();
    els.browse.hidden = true;
    els.browseList.replaceChildren();
    els.resource.hidden = true;
    els.resourceBody.replaceChildren();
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
    if (document.body.hasAttribute("data-remote")) {
      $("signin-title").textContent = message || "Sign in to Khnum";
      els.signinForm.hidden = true;
      $("remote-login").hidden = false;
      $("remote-login").focus();
      return;
    }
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

  function el(tag, className, ...children) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    node.append(...children);
    return node;
  }

  function plural(n, one, many) {
    return `${n} ${n === 1 ? one : many}`;
  }

  function checkTitle(ch) {
    return `${ch.target.service || ch.target.host} / ${ch.target.check}`;
  }

  function checkPlace(ch) {
    return ch.target.service ? `${ch.target.host} · ${ch.target.installation}` : `Machine · ${ch.target.installation}`;
  }

  function resourceName(r) {
    return r.service || r.host;
  }

  function resourcePlace(r) {
    if (r.kind === "machine") return "Machine";
    return r.installation ? `Service on ${r.host} · ${r.installation}` : `Service on ${r.host}`;
  }

  function resourceBadge(r) {
    switch (r.state) {
      case "failing":
        return makeBadge("problem", "Problem");
      case "unknown":
        return makeBadge("stale", "No current result");
      case "expected":
        return makeBadge("none", "Expected outage");
      case "ok":
        return makeBadge("ok", "OK");
      default:
        return makeBadge("none", r.kind === "machine" ? "No machine check" : "Not monitored");
    }
  }

  function resourceLink(id, text) {
    const r = state.resources.get(id);
    const a = el("a", "resource-link", text || (r ? resourceName(r) : id));
    a.href = viewURL(id).href;
    a.title = id;
    a.dataset.resource = id;
    return a;
  }

  function outsideTag(r) {
    return r.in_scope ? "" : " · outside this scope";
  }

  // One line per resource: link, where it is, what is known about it.
  function resourceLines(items) {
    const ul = el("ul", "resource-lines");
    for (const item of items) {
      const r = state.resources.get(item.id);
      const symptoms = r.checks
        .filter((ch) => ch.needs_attention)
        .map((ch) => `${ch.target.check}: ${ch.problem ? explainOutcome(ch.problem.outcome, ch.problem.http_status) : gapText(ch)}`);
      const via = item.through ? ` · through ${resourceName(state.resources.get(item.through))}` : "";
      ul.appendChild(
        el(
          "li",
          "",
          el("span", "resource-line-name", resourceLink(item.id), el("span", "check-secondary", `${resourcePlace(r)}${via}${outsideTag(r)}`), ...symptoms.map((text) => el("span", "", text))),
          resourceBadge(r)
        )
      );
    }
    return ul;
  }

  function affectedItems(affected, sources) {
    return affected.map((a) => ({ id: a.id, through: sources.includes(a.via) ? "" : a.via }));
  }

  function diagnosticsBlock(items) {
    const p = el("div", "attention-meta", "Where to look: ");
    if (items.length === 0) {
      p.append("no diagnostics are declared for this resource.");
    }
    items.forEach((d, i) => {
      if (i > 0) p.append(" · ");
      if (d.url) {
        const a = el("a", "", d.label);
        a.href = d.url;
        a.target = "_blank";
        a.rel = "noopener noreferrer";
        p.append(a);
      } else {
        p.append(d.label);
      }
    });
    return p;
  }

  function confirmedText(ch) {
    if (!ch.last_confirmed) return ["Never"];
    return [ch.last_confirmed.outcome === "ok" ? "OK " : "failing ", makeTimeEl(ch.last_confirmed.measured_at, "ago-with-abs")];
  }

  function gapText(ch) {
    if (!ch.latest) return "No result recorded yet";
    if (ch.gap === "stale") return "Latest result has expired";
    if (ch.gap === "future") return "Measurement timestamp is in the future";
    return explainOutcome(ch.latest.outcome, ch.latest.http_status);
  }

  function buildCheckDetails(ch) {
    const box = el("div", "check-details");
    box.appendChild(el("div", "check-details-title", el("span", "check-primary", ch.target.check), ...checkBadges(ch), makeRecheckButton(ch.id, ch.recheckable !== false)));

    if (ch.problem) {
      box.appendChild(
        el("div", "", explainOutcome(ch.problem.outcome, ch.problem.http_status), el("span", "outcome-code", ch.problem.outcome))
      );
      box.appendChild(el("div", "attention-meta", "Opened ", makeTimeEl(ch.problem.opened_at, "ago-with-abs")));
    }
    if (ch.gap) {
      const line = el("div", ch.problem ? "attention-unknown" : "");
      if (ch.problem) line.append("Current state unknown. ");
      line.append(gapText(ch));
      if (ch.gap === "unreachable") line.append(el("span", "outcome-code", ch.latest.outcome));
      box.appendChild(line);
    } else if (!ch.problem) {
      box.appendChild(el("div", "", explainOutcome(ch.latest.outcome, ch.latest.http_status)));
    }

    const meta = el("div", "attention-meta", "Latest attempt ");
    meta.append(ch.latest ? makeTimeEl(ch.latest.measured_at, "ago-with-abs") : "never");
    meta.append(" · Last confirmed ", ...confirmedText(ch));
    box.appendChild(meta);
    if (ch.expected) {
      const why = el("div", "attention-meta", `${ch.expected.reason} · `);
      why.append(...(ch.expected.until ? ["Ends ", makeTimeEl(ch.expected.until, "abs")] : ["Ends with the next answer"]));
      box.appendChild(why);
    }
    return box;
  }

  function buildIncidentRow(inc) {
    const r = state.resources.get(inc.resource);
    const details = el("div", "attention-details");
    for (const ch of r.checks.filter((c) => c.needs_attention)) {
      details.appendChild(buildCheckDetails(ch));
    }
    if (inc.affected.length > 0) {
      const symptoms = inc.affected.filter((a) => ["failing", "unknown"].includes(state.resources.get(a.id).state)).length;
      const also = symptoms > 0 ? `, ${symptoms} already without a good result` : "";
      details.appendChild(
        el("div", "impact", el("p", "impact-title", `May affect ${plural(inc.affected.length, "machine or service", "machines and services")}${also}`), resourceLines(affectedItems(inc.affected, [inc.resource])))
      );
    }
    if (inc.expected_upstream.length > 0) {
      details.appendChild(
        el("div", "impact", el("p", "impact-title", "Depends on something that is expected to be down"), resourceLines(inc.expected_upstream.map((id) => ({ id }))))
      );
    }
    details.appendChild(diagnosticsBlock(r.diagnostics));
    return el(
      "li",
      "attention-row",
      el("div", "attention-id", el("div", "check-primary", resourceLink(r.id)), el("div", "check-secondary", resourcePlace(r) + outsideTag(r))),
      el("div", "badge-group", resourceBadge(r)),
      details
    );
  }

  function renderAttention(data) {
    const inside = data.incidents.filter((i) => i.in_scope);
    const outside = data.incidents.filter((i) => !i.in_scope);
    els.attention.hidden = inside.length === 0;
    els.incidentsList.replaceChildren(...inside.map(buildIncidentRow));
    els.outside.hidden = outside.length === 0;
    els.outsideList.replaceChildren(...outside.map(buildIncidentRow));
  }

  function buildMaintenanceRow(m) {
    const when = m.active
      ? el("div", "", "Ends ", makeTimeEl(m.ends, "abs"), " · ", makeTimeEl(m.ends, "until"))
      : el("div", "", makeTimeEl(m.starts, "abs"), " – ", makeTimeEl(m.ends, "abs"), " · starts ", makeTimeEl(m.starts, "until"));
    const details = el("div", "attention-details", when);
    details.appendChild(el("div", "impact", el("p", "impact-title", "Covers"), resourceLines(m.resources.map((id) => ({ id })))));
    if (m.affected.length > 0) {
      details.appendChild(
        el("div", "impact", el("p", "impact-title", "May also affect. Problems there still need attention"), resourceLines(affectedItems(m.affected, m.resources)))
      );
    }
    return el(
      "li",
      "attention-row",
      el("div", "attention-id", el("strong", "", m.reason)),
      el("div", "badge-group", makeBadge("none", m.active ? "Maintenance now" : "Planned")),
      details
    );
  }

  function buildSleepRow(host, checks) {
    const last = checks.map((ch) => ch.last_confirmed).filter(Boolean).sort((a, b) => Date.parse(b.measured_at) - Date.parse(a.measured_at))[0];
    const seen = el("div", "attention-meta", `${plural(checks.length, "check", "checks")} without an answer · Last answered `);
    seen.append(last ? makeTimeEl(last.measured_at, "ago-with-abs") : "never", " · Ends with the next answer");
    return el(
      "li",
      "attention-row",
      el("div", "attention-id", el("div", "check-primary", resourceLink(host)), el("div", "check-secondary", "Machine")),
      el("div", "badge-group", makeBadge("none", "Asleep")),
      el("div", "attention-details", el("div", "", checks[0].expected.reason), seen)
    );
  }

  function renderExpected(data) {
    const asleep = new Map();
    for (const ch of data.checks) {
      if (ch.expected && ch.expected.kind === "sleep") {
        asleep.set(ch.target.host, [...(asleep.get(ch.target.host) || []), ch]);
      }
    }
    const rows = [
      ...data.maintenance.filter((m) => m.active).map(buildMaintenanceRow),
      ...[...asleep].map(([host, checks]) => buildSleepRow(host, checks)),
      ...data.maintenance.filter((m) => !m.active).map(buildMaintenanceRow),
    ];
    els.expected.hidden = rows.length === 0;
    els.expectedList.replaceChildren(...rows);
  }

  // Without a query the list shows the scope. A query searches every scope.
  function renderBrowse() {
    const all = [...state.resources.values()];
    const words = els.searchInput.value.toLowerCase().split(/\s+/).filter(Boolean);
    const matches = (r) => {
      const text = [r.id, ...r.checks.map((ch) => ch.target.check)].join(" ").toLowerCase();
      return words.every((w) => text.includes(w));
    };
    const found = all.filter((r) => (words.length > 0 ? matches(r) : r.in_scope));
    els.browse.hidden = false;
    els.searchNote.textContent =
      words.length > 0
        ? found.length > 0
          ? `${plural(found.length, "match", "matches")} in all scopes`
          : "No declared machine or service matches."
        : `${plural(found.length, "machine or service", "machines and services")} in this scope`;

    const hosts = new Map();
    for (const r of found) {
      hosts.set(r.host, [...(hosts.get(r.host) || []), r]);
    }
    els.browseList.hidden = hosts.size === 0;
    els.browseList.replaceChildren(
      ...[...hosts].map(([host, items]) => {
        const machine = state.resources.get(host);
        const services = items.filter((r) => r.kind === "service");
        const row = el(
          "li",
          "attention-row",
          el("div", "attention-id", el("div", "check-primary", resourceLink(host)), el("div", "check-secondary", `Machine${outsideTag(machine)}`)),
          el("div", "badge-group", resourceBadge(machine))
        );
        if (services.length > 0) {
          row.appendChild(el("div", "attention-details", resourceLines(services.map((r) => ({ id: r.id })))));
        }
        return row;
      })
    );
  }

  function renderResource(data) {
    const id = state.selectedResource;
    const r = state.resources.get(id);
    els.resource.hidden = false;
    els.resourceBack.href = viewURL("").href;
    if (!r) {
      els.resourceHeading.textContent = "Not found";
      els.resourceBadge.replaceChildren();
      els.resourceKind.textContent = `"${id}" is not declared in this configuration.`;
      els.resourceBody.replaceChildren();
      return;
    }
    els.resourceHeading.textContent = resourceName(r);
    els.resourceBadge.replaceChildren(resourceBadge(r));
    els.resourceKind.textContent = resourcePlace(r) + outsideTag(r);

    const block = (title, ...content) => el("div", "subsection", el("h3", "subsection-heading", title), ...content);
    const card = (...content) => el("div", "resource-card", ...content);
    const note = (text) => el("p", "muted-note", text);
    const windows = data.maintenance.filter((m) => m.resources.includes(id));
    const body = [
      block(
        `Checks (${r.checks.length})`,
        r.checks.length > 0
          ? card(...r.checks.map(buildCheckDetails))
          : note(r.kind === "machine" ? "No check covers the machine itself." : "No check covers this service.")
      ),
    ];
    if (r.sleeps) {
      body.push(block("Expected sleep", note(`${r.sleeps}. No answer from the whole machine needs no attention.`)));
    }
    if (windows.length > 0) {
      body.push(block("Maintenance", el("ul", "attention-list", ...windows.map(buildMaintenanceRow))));
    }
    body.push(
      block(
        `Depends on (${r.depends_on.length})`,
        r.depends_on.length > 0 ? card(resourceLines(r.depends_on.map((dep) => ({ id: dep })))) : note("No dependencies are declared.")
      ),
      block(
        `May be affected if this stops (${r.affected.length})`,
        r.affected.length > 0 ? card(resourceLines(affectedItems(r.affected, [id]))) : note("Nothing declared depends on this.")
      ),
      block("Diagnostics", card(diagnosticsBlock(r.diagnostics)))
    );
    els.resourceBody.replaceChildren(...body);
  }

  // Polling rebuilds the lists, so keyboard focus moves to the same control again.
  function keepFocus(render) {
    const active = document.activeElement;
    const key = (node) => node.dataset.resource || node.dataset.checkId;
    const list = active && key(active) ? active.closest("[data-live]") : null;
    const wanted = list && key(active);
    const same = () => [...list.querySelectorAll(active.tagName)].filter((node) => key(node) === wanted);
    const index = list ? same().indexOf(active) : -1;
    render();
    if (list) {
      const controls = same();
      const target = controls[index] || controls[0];
      if (target) target.focus({ preventScroll: true });
    }
  }

  function renderDetails(data) {
    keepFocus(() => {
      if (state.selectedResource) {
        for (const s of [els.attention, els.outside, els.expected, els.browse, els.checks, els.unmonitored]) {
          s.hidden = true;
        }
        renderResource(data);
        return;
      }
      els.resource.hidden = true;
      renderAttention(data);
      renderExpected(data);
      renderBrowse();
      renderChecksTable(data);
      renderUnmonitored(data.unmonitored);
    });
  }

  function showResource(id, pushHistory) {
    if (pushHistory) {
      window.history.pushState({}, "", viewURL(id));
    }
    state.selectedResource = id;
    if (!state.data) return;
    renderDetails(state.data);
    if (id) {
      els.resourceHeading.focus({ preventScroll: true });
      els.resource.scrollIntoView({ block: "start" });
    } else {
      els.verdictHeading.focus();
    }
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
    p1.appendChild(resourceLink(ch.resource, checkTitle(ch)));
    const p2 = document.createElement("span");
    p2.className = "cell-sub check-secondary";
    p2.textContent = checkPlace(ch);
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
    tdAction.appendChild(makeRecheckButton(ch.id, ch.recheckable !== false));

    tr.append(tdCheck, tdStatus, tdLatest, tdValid, tdConf, tdAction);
    return tr;
  }

  function isCheckRunning(checkId) {
    if (state.pendingRechecks.has(checkId)) return true;
    return state.rechecks.some((op) => op.check_id === checkId && op.status === "running");
  }

  function makeRecheckButton(checkId, recheckable = true) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "btn btn-secondary btn-sm recheck-btn";
    btn.dataset.checkId = checkId;
    btn.dataset.recheckable = recheckable ? "true" : "false";
    applyRecheckButtonState(btn, checkId);
    btn.addEventListener("click", () => {
      if (btn.dataset.recheckable !== "false") {
        triggerRecheck(checkId);
      }
    });
    return btn;
  }

  function applyRecheckButtonState(btn, checkId) {
    if (btn.dataset.recheckable === "false") {
      btn.disabled = true;
      btn.textContent = "Read-only";
      btn.title = "Read-only feed check cannot be rechecked on demand.";
      return;
    }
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
    p1.textContent = checkTitle(op);
    const p2 = document.createElement("span");
    p2.className = "cell-sub check-secondary";
    p2.textContent = checkPlace(op);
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

    state.resources = new Map(data.resources.map((r) => [r.id, r]));
    const variant = ["healthy", "expected", "degraded", "incomplete", "empty"].includes(data.verdict) ? data.verdict : "none";
    const iconKind =
      variant === "healthy" ? "ok" : variant === "degraded" ? "problem" : variant === "incomplete" || variant === "expected" ? "stale" : "none";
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

    els.countExpectedItem.hidden = c.expected === 0;
    els.countExpected.textContent = String(c.expected);

    renderCoverageNote(c);

    document.title = `${heading} · ${data.scope.label} · Khnum`;
    announceIfChanged(`${heading}: ${summary}`);

    const sig = JSON.stringify({
      scope: data.scope,
      verdict: data.verdict,
      counts: data.counts,
      checks: data.checks,
      unmonitored: data.unmonitored,
      resources: data.resources,
      incidents: data.incidents,
      maintenance: data.maintenance,
    });
    if (sig !== state.lastSignature) {
      state.lastSignature = sig;
      renderDetails(data);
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
        for (const s of [els.resource, els.attention, els.outside, els.expected, els.browse, els.checks]) {
          s.hidden = true;
        }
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
    state.selectedResource = pushHistory ? "" : readResourceFromURL();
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

  els.searchInput.addEventListener("input", () => {
    if (state.data) renderBrowse();
  });

  els.app.addEventListener("click", (e) => {
    if (e.target.closest('a[href="#unmonitored"]') && state.selectedResource) {
      showResource("", true);
      return;
    }
    const link = e.target.closest("a[data-resource], #resource-back");
    if (!link || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    showResource(link.dataset.resource || "", true);
  });

  window.addEventListener("popstate", () => {
    const scopeId = readScopeFromURL();
    if (!state.authenticated) return;
    if (scopeId && scopeId !== state.selectedScope) {
      switchScope(scopeId, false);
    } else if (readResourceFromURL() !== state.selectedResource) {
      showResource(readResourceFromURL(), false);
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
