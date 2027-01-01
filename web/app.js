(() => {
  "use strict";

  const POLL_INTERVAL_MS = 5000;
  const RECHECK_POLL_MS = 600;
  const FETCH_TIMEOUT_MS = 4000;
  const UNCONFIRMED_AFTER_MS = 15000;

  const $ = (id) => document.getElementById(id);

  const PL = document.documentElement.lang === "pl";
  const LOCALE = document.documentElement.lang;
  const t = (en, pl) => (PL ? pl : en);
  if (PL) {
    for (const node of document.querySelectorAll("[data-pl]")) node.textContent = node.dataset.pl;
  }

  const els = {
    signin: $("signin"),
    signinForm: $("signin-form"),
    tokenInput: $("token-input"),
    toggleToken: $("toggle-token"),
    tokenError: $("token-error"),
    signinSubmit: $("signin-submit"),
    signinFooter: $("signin-footer"),

    app: $("app"),
    topbarScope: $("topbar-scope"),
    scopeSelect: $("scope-select"),
    freshnessText: $("freshness-text"),
    refreshBtn: $("refresh-btn"),
    signout: $("signout"),

    verdict: $("verdict"),
    verdictIcon: $("verdict-icon"),
    verdictHeading: $("verdict-heading"),
    verdictSummary: $("verdict-summary"),
    staleDataLabel: $("stale-data-label"),

    attention: $("attention"),
    incidentsList: $("incidents-list"),
    outside: $("outside"),
    outsideList: $("outside-list"),
    expected: $("expected"),
    expectedList: $("expected-list"),

    backups: $("backups"),
    backupsSummary: $("backups-summary"),
    backupsList: $("backups-list"),

    deployments: $("deployments"),
    deploymentsSummary: $("deployments-summary"),
    deploymentsList: $("deployments-list"),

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
    resourceTech: $("resource-tech"),
    resourceTechList: $("resource-tech-list"),

    recheckFeedback: $("recheck-feedback"),
    rechecks: $("rechecks"),
    rechecksList: $("rechecks-list"),

    liveStatus: $("live-status"),
  };

  const state = {
    authenticated: false,
    canRecheck: true,
    canApply: false,
    selectedScope: readScopeFromURL(),
    selectedResource: readResourceFromURL(),
    resources: new Map(),
    measurements: null,
    data: null,
    rechecks: [],
    rechecksSignature: "",
    pendingRechecks: new Set(),
    openUpdates: new Set(),
    openBackups: new Set(),
    awaitedRecheck: "",
    runMachines: new Map(), // chosen for the next check of an operation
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

  function viewURL(resourceId, detail = "list") {
    const url = new URL(window.location.pathname, window.location.origin);
    if (state.selectedScope) url.searchParams.set("scope", state.selectedScope);
    if (state.page !== "overview") url.searchParams.set("page", state.page);
    if (state.tab !== "list") url.searchParams.set("tab", state.tab);
    if (resourceId && detail !== "list") url.searchParams.set("detail", detail);
    if (resourceId) url.searchParams.set("resource", resourceId);
    return url;
  }

  function writeScopeToURL(scopeId, replace) {
    const url = new URL(window.location.href);
    url.searchParams.delete("resource");
    url.searchParams.delete("detail");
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
    if (sec < 60) return t(`${sec}s`, `${sec} s`);
    const min = Math.floor(sec / 60);
    if (min < 60) return t(`${min}m`, `${min} min`);
    const hr = Math.floor(min / 60);
    if (hr < 24) return t(`${hr}h`, `${hr} godz.`);
    const day = Math.floor(hr / 24);
    return t(`${day}d`, day === 1 ? "1 dzień" : `${day} dni`);
  }

  function formatLocalTime(iso) {
    const d = new Date(iso);
    const now = new Date(serverNowMs());
    const sameDay =
      d.getFullYear() === now.getFullYear() &&
      d.getMonth() === now.getMonth() &&
      d.getDate() === now.getDate();
    const timePart = d.toLocaleTimeString(LOCALE, { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
    if (sameDay) {
      return timePart;
    }
    const datePart = d.toLocaleDateString(LOCALE, { day: "numeric", month: "short", year: "numeric" });
    return `${datePart}, ${timePart}`;
  }

  function agoText(ms) {
    const age = formatDuration(ms);
    return t(`${age} ago`, `${age} temu`);
  }

  function makeTimeEl(iso, mode) {
    const node = document.createElement("time");
    node.dateTime = iso;
    node.title = new Date(iso).toISOString();
    node.dataset.iso = iso;
    node.dataset.mode = mode;
    updateTimeEl(node);
    return node;
  }

  function updateTimeEl(node) {
    const iso = node.dataset.iso;
    if (!iso) return;
    const ms = Date.parse(iso);
    const now = serverNowMs();
    const mode = node.dataset.mode;
    if (mode === "ago-with-abs") {
      node.textContent = `${agoText(now - ms)} · ${formatLocalTime(iso)}`;
    } else if (mode === "ago") {
      node.textContent = agoText(now - ms);
    } else if (mode === "abs") {
      node.textContent = formatLocalTime(iso);
    } else if (mode === "until") {
      const left = formatDuration(ms - now);
      node.textContent = ms > now ? t(`in ${left}`, `za ${left}`) : t("now", "teraz");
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
      badges.push(makeBadge("problem", t("Problem", "Nie działa")));
    }
    if (ch.expected) {
      badges.push(makeBadge("none", ch.expected.kind === "sleep" ? t("Expected sleep", "Oczekiwane uśpienie") : t("Maintenance", "Prace serwisowe")));
    } else if (ch.gap === "stale") {
      badges.push(makeBadge("stale", t("Stale", "Nieaktualne")));
    } else if (ch.gap === "future") {
      badges.push(makeBadge("stale", t("Clock skew", "Zły zegar")));
    } else if (ch.gap === "unreachable") {
      badges.push(makeBadge("unreachable", ch.mount ? t("Not measured", "Brak pomiaru") : t("Unreachable", "Brak odpowiedzi")));
    } else if (ch.gap === "never_observed") {
      badges.push(makeBadge("none", t("Never observed", "Brak pomiaru")));
    } else if (!ch.problem && ch.latest) {
      badges.push(makeBadge("ok", ch.mount ? t("Measured", "Zmierzone") : t("OK", "Działa")));
    }
    return badges;
  }

  function explainOutcome(outcome, httpStatus) {
    switch (outcome) {
      case "ok":
        return t("Working", "Działa");
      case "unexpected_status":
        return httpStatus ? t(`Returned error ${httpStatus}`, `Zwraca błąd ${httpStatus}`) : t("Unexpected HTTP status", "Zwraca błąd");
      case "unexpected_body":
        return t("Responded with something else than expected", "Odpowiada inaczej, niż powinno");
      case "body_too_large":
        return t("Response is too large", "Odpowiedź jest za duża");
      case "timeout":
        return t("No answer in time", "Nie odpowiada na czas");
      case "disallowed_address":
        return t("The target address is not allowed", "Adres celu jest niedozwolony");
      case "job_failed":
        return t("The job reported a failure", "Zadanie zgłosiło błąd");
      case "certificate_error":
        return t("The certificate is not valid", "Certyfikat jest nieprawidłowy");
      case "read_error":
        return t("Could not read from the source", "Nie udało się odczytać źródła");
      case "not_mounted":
        return t("Nothing is mounted here", "Nic nie jest tu zamontowane");
      case "sleeping":
        return t("Reported sleep", "Zgłoszono uśpienie");
      case "stopped":
        return t("Reported shutdown", "Zgłoszono wyłączenie");
      case "unmeasured":
        return t("The machine could not measure this", "Maszyna nie zdołała tego zmierzyć");
      case "gatus_failed":
        return t("Gatus reports a failure without a cause", "Gatus zgłasza awarię bez podania przyczyny");
      case "gatus_missing_endpoint":
        return t("Gatus does not have this check", "Gatus nie ma tej kontroli");
      case "gatus_no_results":
        return t("Gatus has no results yet", "Gatus nie ma jeszcze wyników");
      case "gatus_invalid_result":
        return t("Gatus returned an incomplete result", "Gatus zwrócił niepełny wynik");
      case "gatus_ambiguous_result":
        return t("Gatus returned conflicting results", "Gatus zwrócił sprzeczne wyniki");
      default:
        return t("No result yet", "Brak wyniku");
    }
  }

  function formatBytes(bytes) {
    const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
    let i = 0;
    while (bytes >= 1024 && i < units.length - 1) {
      bytes /= 1024;
      i += 1;
    }
    return `${bytes.toLocaleString(LOCALE, { maximumFractionDigits: bytes < 10 && i > 0 ? 1 : 0 })} ${units[i]}`;
  }

  function freeSpace(u) {
    const [free, total] = [formatBytes(u.available_bytes), formatBytes(u.total_bytes)];
    return t(`${free} of ${total}`, `${free} z ${total}`);
  }

  // An expired reading says what was free then, never what is free now.
  function filesystemLines(ch) {
    const u = ch.latest && ch.latest.filesystem;
    if (!u) return [];
    const percent = Math.floor((100 * u.available_bytes) / u.total_bytes);
    const space = `${freeSpace(u)} (${percent}%)`;
    const more = [];
    if (u.shared_space) {
      more.push(t(
        `Shared space (${u.shared_space}). Do not add free space across mounts in this pool.`,
        `Wspólne miejsce (${u.shared_space}). Nie sumuj wolnego miejsca w punktach montowania z tej samej puli.`
      ));
    }
    const reserved = u.free_bytes - u.available_bytes;
    if (reserved > 0) more.push(t(`Reserved for the system: ${formatBytes(reserved)}`, `Zarezerwowane dla systemu: ${formatBytes(reserved)}`));
    if (u.inodes_total > 0) {
      const [free, total] = [u.inodes_free.toLocaleString(LOCALE), u.inodes_total.toLocaleString(LOCALE)];
      more.push(t(`Free inodes: ${free} of ${total}`, `Wolne i-węzły: ${free} z ${total}`));
    }
    return [
      el("div", ch.gap ? "attention-meta" : "", ch.gap ? t("Free at that time: ", "Było wtedy wolne: ") : t("Free: ", "Wolne: "), space),
      more.length > 0 ? el("div", "attention-meta", more.join(" · ")) : "",
    ];
  }

  // Up to three names of the resources behind the given checks.
  function namesOf(resources) {
    return joinNames(resources.map(resourceName));
  }

  function joinNames(all) {
    const names = [...new Set(all)];
    const more = names.length - 3;
    return names.slice(0, 3).join(", ") + (more > 0 ? t(` and ${more} more`, ` i jeszcze ${more}`) : "");
  }

  function checkedNames(data, wanted) {
    return joinNames(
      data.checks.filter(wanted).map((ch) => {
        const name = resourceName(state.resources.get(ch.resource));
        return ch.mount ? `${name} (${ch.mount})` : name;
      })
    );
  }

  const isProblem = (ch) => ch.needs_attention && ch.problem;
  const isGap = (ch) => ch.needs_attention && !ch.problem;

  function unmonitoredEntry(r) {
    if (r.kind !== "service") return undefined;
    return state.data.unmonitored.find(
      (u) => u.host === r.host && u.service === r.service && (!u.installation || u.installation === r.installation)
    );
  }

  function lateBackupNames(data) {
    const names = data.backups ? data.backups.services.filter((s) => s.state === "none" || s.state === "partial").map((s) => s.name) : [];
    return joinNames(names);
  }

  function unitNames(data, unitState) {
    return joinNames(data.deployments ? data.deployments.units.filter((u) => u.state === unitState).map((u) => u.name) : []);
  }

  // What backups and deployments add to the verdict, the most urgent first.
  function sideFindings(data) {
    const late = lateBackupNames(data);
    const degraded = unitNames(data, "degraded");
    const unseen = unitNames(data, "unknown");
    return {
      problems: [
        degraded && t(`Containers are not healthy: ${degraded}`, `Kontenery nie działają prawidłowo: ${degraded}`),
        late && t(`No fresh copy: ${late}`, `Brak świeżej kopii: ${late}`),
      ].filter(Boolean),
      gaps: [
        data.backups && data.backups.unknown && t("The state of the backups is unknown", "Nie wiem, jaki jest stan kopii"),
        data.deployments && data.deployments.unknown && t("The state of the deployments is unknown", "Nie wiem, jaki jest stan wdrożeń"),
        unseen && t(`Not known whether it runs: ${unseen}`, `Nie wiem, czy działa: ${unseen}`),
      ].filter(Boolean),
    };
  }

  // The finding that serves as the heading, unless the checks have a worse one.
  function headingFinding(data) {
    if (data.counts.problems > 0) return "";
    const side = sideFindings(data);
    return side.problems[0] || (data.counts.gaps === 0 && side.gaps[0]) || "";
  }

  function verdictHeadingText(data) {
    const finding = headingFinding(data);
    if (finding) return finding;
    switch (data.verdict) {
      case "healthy":
        return t("0 failures", "0 awarii");
      case "expected":
        return t("Expected outage", "Planowana przerwa lub sen");
      case "degraded": {
        const names = checkedNames(data, isProblem);
        return t(`Not working: ${names}`, `Nie działa: ${names}`);
      }
      case "incomplete": {
        const names = checkedNames(data, isGap);
        return t(`No current data: ${names}`, `Brak świeżych danych: ${names}`);
      }
      case "empty":
        return t("Nothing is checked here", "Niczego tu nie sprawdzam");
      default:
        return t("Status unknown", "Stan nieznany");
    }
  }

  function verdictSummaryText(data) {
    const c = data.counts;
    const parts = [];
    if (c.required > 0) {
      parts.push(` ${data.scope.label} · ${c.current}/${c.required} ` + t("current", "aktualnych"));
    }
    const side = sideFindings(data);
    const heading = headingFinding(data);
    parts.push(...[...side.problems, ...side.gaps].filter((text) => text !== heading).map((text) => `${text}.`));
    const gaps = checkedNames(data, isGap);
    if (data.verdict === "degraded" && gaps) {
      parts.push(t(`No current data: ${gaps}.`, `Brak świeżych danych: ${gaps}.`));
    }
    if (c.expected > 0) {
      const names = checkedNames(data, (ch) => ch.expected && !ch.needs_attention);
      parts.push(t(`Expected to be unavailable: ${names}.`, `Zgodnie z planem niedostępne: ${names}.`));
    }
    const unchecked = data.resources.filter((r) => r.checks.length === 0 && unmonitoredEntry(r));
    if (unchecked.length > 0 && data.verdict !== "healthy") {
      parts.push(t(`Not checked: ${namesOf(unchecked)}.`, `Bez kontroli: ${namesOf(unchecked)}.`));
    }
    return parts.join(" ");
  }

  function setVerdictBanner(variant, iconKind, heading, summary) {
    els.verdict.className = `verdict verdict-${variant}`;
    els.verdictIcon.replaceChildren(createIcon(iconKind, 18));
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
    clearMeasurements();
    metrics.clear();
    state.resources.clear();
    menu(false);
    for (const id of ["dashboard", "page-tabs", "empty-view"]) $(id).hidden = true;
    $("pinned").replaceChildren();
    state.data = null;
    state.lastSignature = "";
    state.lastSuccessAt = 0;
    state.pollFailed = false;
    if (!keepScopes) {
      els.scopeSelect.replaceChildren();
      delete els.scopeSelect.dataset.sig;
    }
    els.staleDataLabel.hidden = true;
    els.attention.hidden = true;
    els.incidentsList.replaceChildren();
    els.outside.hidden = true;
    els.outsideList.replaceChildren();
    els.expected.hidden = true;
    els.expectedList.replaceChildren();
    els.backups.hidden = true;
    els.backupsList.replaceChildren();
    els.deployments.hidden = true;
    els.deploymentsList.replaceChildren();
    $("declaration").hidden = true;
    if (!keepScopes) declaration.clear();
    $("operations").hidden = true;
    $("operations-list").replaceChildren();
    clearTimeout(operations.timer);
    clearRuns();
    Object.assign(operations, { view: null, missing: false, failed: false, at: 0, signature: "" });
    els.browse.hidden = true;
    els.browseList.replaceChildren();
    els.resource.hidden = true;
    els.resourceBody.replaceChildren();
    els.rechecks.hidden = true;
    els.rechecksList.replaceChildren();
    els.recheckFeedback.hidden = true;
    els.recheckFeedback.textContent = "";
    state.rechecks = [];
    state.rechecksSignature = "";
    state.pendingRechecks.clear();
    state.awaitedRecheck = "";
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
    document.title = t("Sign in · Khnum", "Logowanie · Khnum");
    const host = window.location.host;
    els.signinFooter.textContent = isLoopbackHostname(window.location.hostname)
      ? t(`Local panel · ${host}`, `Panel lokalny · ${host}`)
      : t(`Connected to ${host}`, `Połączono z ${host}`);
    if (document.body.hasAttribute("data-remote")) {
      $("signin-title").textContent = message || t("Sign in to Khnum", "Zaloguj się do Khnuma");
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
    const prev = verdictHeadingText(state.data);
    const heading = t("Current state unknown", "Stan nieznany");
    setVerdictBanner(
      "none",
      "none",
      heading,
      t(`Last update was ${age} ago: ${prev}.`, `Ostatnie dane przyszły ${age} temu: ${prev}.`)
    );
    els.staleDataLabel.hidden = false;
    document.title = `${heading} · Khnum`;
    announceIfChanged(heading);
  }

  function updateFreshnessLabel() {
    els.freshnessText.classList.toggle("retry", state.pollFailed);
    if (state.lastSuccessAt === 0) {
      els.freshnessText.textContent = state.pollFailed ? t("Update failed", "Nie udało się odświeżyć") : t("Loading…", "Wczytuję…");
      return;
    }
    if (state.pollFailed) {
      els.freshnessText.textContent = isViewUnconfirmed()
        ? t("Unconfirmed", "Niepotwierdzone")
        : t("Update failed. Retrying…", "Nie udało się odświeżyć. Ponawiam…");
    } else {
      els.freshnessText.textContent = state.data ? formatLocalTime(state.data.generated_at) : "";
    }
  }

  function onSecondTick() {
    if (!state.authenticated) return;
    updateFreshnessLabel();
    if (state.measurements?.expires <= Date.now()) measurementStatus(state.measurements);
    const timeEls = els.app.querySelectorAll("time[data-iso]");
    for (const node of timeEls) {
      updateTimeEl(node);
    }
    if (state.data && isViewUnconfirmed()) {
      renderUnconfirmedState();
    }
  }

  function renderScopes(scopes, activeId) {
    els.topbarScope.hidden = scopes.length < 2;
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

  function el(tag, className, ...children) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    node.append(...children);
    return node;
  }

  function resourceName(r) {
    return r.name || r.service || r.host;
  }

  function resourceOf(target) {
    return [...state.resources.values()].find(
      (r) =>
        r.host === target.host &&
        (r.service || "") === (target.service || "") &&
        (r.kind === "machine" || (r.installation || "") === (target.installation || ""))
    );
  }

  function targetName(target) {
    const r = resourceOf(target);
    return r ? resourceName(r) : target.service || target.host;
  }

  function resourcePlace(r) {
    if (r.kind === "machine") return t("Machine", "Maszyna");
    const host = hostName(r);
    if (!host) return t("Service", "Usługa");
    return t(`Service on ${host}`, `Usługa · ${host}`);
  }

  // What is known about a resource in one short line, and the check it comes from.
  function resourceStatus(r) {
    const ch = r.checks.find(isProblem) || r.checks.find(isGap) || r.checks.find((c) => c.expected) || r.checks[0];
    if (!ch) return { kind: "none", text: t("Not checked", "Niesprawdzane") };
    if (isProblem(ch)) {
      const text = explainOutcome(ch.problem.outcome, ch.problem.http_status);
      return { kind: "problem", ch, text: ch.gap ? `${text} · ${t("no current data", "brak świeżych danych")}` : text };
    }
    if (isGap(ch)) return { kind: "stale", ch, text: gapText(ch) };
    if (ch.expected) {
      return { kind: "none", ch, text: ch.expected.kind === "sleep" ? t("Expected sleep", "Oczekiwane uśpienie") : t("Maintenance", "Prace serwisowe") };
    }
    const mounts = r.checks.filter((c) => c.mount && c.latest && c.latest.filesystem);
    const space = mounts.map((c) => `${c.mount} ${freeSpace(c.latest.filesystem)}`).join(" · ");
    const works = ch.mount ? "" : ch.latest?.http_status ? "HTTP " + ch.latest.http_status : explainOutcome("ok");
    return { kind: "ok", ch, text: [works, space && `${t("Free", "Wolne")}: ${space}`].filter(Boolean).join(" · ") };
  }

  function resourceBadge(r) {
    switch (r.state) {
      case "failing":
        return makeBadge("problem", t("Not working", "Nie działa"));
      case "unknown":
        return makeBadge("stale", t("No current data", "Brak świeżych danych"));
      case "expected":
        return makeBadge("none", t("Expected outage", "Zgodnie z planem"));
      case "ok":
        return makeBadge("ok", t("Working", "Działa"));
      default:
        return makeBadge("none", t("Not checked", "Niesprawdzane"));
    }
  }

  function resourceLink(id, className, ...content) {
    const a = el("a", className, ...(content.length > 0 ? content : [resourceName(state.resources.get(id))]));
    a.href = viewURL(id).href;
    a.dataset.resource = id;
    return a;
  }

  function outsideTag(r) {
    return r.in_scope || r.fromFeed ? "" : t(" · outside this scope", " · poza tym zakresem");
  }

  function resourceRow(r, secondary) {
    const status = resourceStatus(r);
    const partly = r.checks.length > 0 && unmonitoredEntry(r) ? t(" · partly checked", " · sprawdzane częściowo") : "";
    const icon = el("span", `status-icon status-${status.kind}`);
    icon.appendChild(createIcon(status.kind, 18));
    const time = el("span", "row-time");
    if (status.ch && status.ch.latest) time.append(makeTimeEl(status.ch.latest.measured_at, "ago"));
    return el(
      "li",
      "",
      resourceLink(
        r.id,
        "row-link",
        icon,
        el("span", "row-text", el("span", "row-name", resourceName(r)), el("span", "row-status", status.text + partly + (secondary || ""))),
        time,
        el("span", "row-chevron", "›")
      )
    );
  }

  // One row per resource: name, what is known about it and where it is.
  function resourceLines(items) {
    return el(
      "ul",
      "rows",
      ...items.map((item) => {
        const r = state.resources.get(item.id);
        const via = item.through ? t(` · through ${resourceName(state.resources.get(item.through))}`, ` · przez: ${resourceName(state.resources.get(item.through))}`) : "";
        return resourceRow(r, ` · ${resourcePlace(r)}${via}${outsideTag(r)}`);
      })
    );
  }

  function affectedItems(affected, sources) {
    return affected.map((a) => ({ id: a.id, through: sources.includes(a.via) ? "" : a.via }));
  }

  function diagnosticsBlock(items) {
    const p = el("div", "attention-meta", t("Where to look: ", "Gdzie zajrzeć: "));
    if (items.length === 0) {
      p.append(t("no place is declared.", "nie podano miejsca."));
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

  function gapText(ch) {
    if (!ch.latest) return t("No result yet", "Brak wyniku");
    if (ch.gap === "stale") return t("Latest result has expired", "Ostatni wynik jest nieaktualny");
    if (ch.gap === "future") return t("The measurement time is in the future", "Czas pomiaru jest z przyszłości");
    return explainOutcome(ch.latest.outcome, ch.latest.http_status);
  }

  function buildCheckDetails(ch, showName) {
    const box = el("div", "check-details");
    const line = (className, ...content) => box.appendChild(el("div", className, ...content));
    if (showName || ch.mount) line("check-details-title", el("strong", "", ch.mount ? t(`Disk space on ${ch.mount}`, `Miejsce na ${ch.mount}`) : ch.target.check), ...checkBadges(ch));

    if (ch.problem) {
      line("", explainOutcome(ch.problem.outcome, ch.problem.http_status));
      line("attention-meta", t("Since ", "Od: "), makeTimeEl(ch.problem.opened_at, "ago-with-abs"));
    }
    if (ch.gap) {
      line(ch.problem ? "attention-unknown" : "", (ch.problem ? t("Current state unknown. ", "Nie wiem, jak jest teraz. ") : "") + gapText(ch));
    }
    if (!ch.problem && !ch.gap && ch.latest?.http_status) line("", "HTTP " + ch.latest.http_status);
    box.append(...filesystemLines(ch));
    const meta = line("attention-meta", t("Checked ", "Sprawdzone: "), ch.latest ? makeTimeEl(ch.latest.measured_at, "ago-with-abs") : t("never", "nigdy"));
    if (ch.gap && ch.last_confirmed) {
      meta.append(
        t(" · Last certain result: ", " · Ostatni pewny wynik: "),
        ch.last_confirmed.outcome === "ok" ? (ch.mount ? t("measured, ", "zmierzone, ") : t("working, ", "działa, ")) : ch.mount ? t("not mounted, ", "niezamontowane, ") : t("not working, ", "nie działa, "),
        makeTimeEl(ch.last_confirmed.measured_at, "ago-with-abs")
      );
    }
    if (ch.expected) {
      line(
        "attention-meta",
        `${ch.expected.reason} · `,
        ...(ch.expected.until
          ? [t("Ends ", "Koniec: "), makeTimeEl(ch.expected.until, "abs")]
          : [t("Ends with the next answer", "Do następnej odpowiedzi")])
      );
    }
    if (ch.recheckable !== false) line("check-actions", makeRecheckButton(ch.id));
    return box;
  }

  function checkDetails(checks) {
    return checks.map((ch) => buildCheckDetails(ch, checks.length > 1));
  }

  function buildIncidentRow(inc) {
    const r = state.resources.get(inc.resource);
    const details = el("div", "attention-details");
    details.append(...checkDetails(r.checks.filter((c) => c.needs_attention)));
    if (inc.affected.length > 0) {
      details.appendChild(
        el("div", "impact", el("p", "impact-title", t("May affect", "Może to dotyczyć także")), resourceLines(affectedItems(inc.affected, [inc.resource])))
      );
    }
    if (inc.expected_upstream.length > 0) {
      details.appendChild(
        el("div", "impact", el("p", "impact-title", t("Depends on something that is expected to be down", "Zależy od czegoś, co zgodnie z planem nie działa")), resourceLines(inc.expected_upstream.map((id) => ({ id }))))
      );
    }
    details.appendChild(diagnosticsBlock(r.diagnostics));
    return el(
      "li",
      "attention-row",
      el("div", "attention-id", resourceLink(r.id, "resource-link"), el("div", "attention-meta", resourcePlace(r) + outsideTag(r))),
      el("div", "badge-group", resourceBadge(r)),
      details
    );
  }

  function renderAttention(data) {
    const inside = data.incidents.filter((i) => i.in_scope);
    const outside = data.incidents.filter((i) => !i.in_scope);
    els.attention.hidden = inside.length === 0;
    els.incidentsList.replaceChildren(...inside.map(buildIncidentRow));
    const grouped = new Set(data.incidents.flatMap(i => [i.resource, ...i.affected.map(a => a.id)]));
    // A pin selects graphs only. Keep even a quiet, unrelated machine visible on failure.
    const other = data.resources.filter(r => !grouped.has(r.id) && r.checks.some(c => c.needs_attention));
    els.outside.hidden = outside.length === 0 && other.length === 0;
    els.outsideList.replaceChildren(...outside.map(buildIncidentRow), ...other.map(r => resourceRow(r, resourcePlace(r) ? " · " + resourcePlace(r) : "")));
  }

  function buildMaintenanceRow(m) {
    const when = m.active
      ? el("div", "", t("Ends ", "Koniec: "), makeTimeEl(m.ends, "abs"), " · ", makeTimeEl(m.ends, "until"))
      : el("div", "", makeTimeEl(m.starts, "abs"), " – ", makeTimeEl(m.ends, "abs"), t(" · starts ", " · początek "), makeTimeEl(m.starts, "until"));
    const details = el("div", "attention-details", when);
    details.appendChild(el("div", "impact", el("p", "impact-title", t("Covers", "Obejmuje")), resourceLines(m.resources.map((id) => ({ id })))));
    if (m.affected.length > 0) {
      details.appendChild(
        el("div", "impact", el("p", "impact-title", t("May also affect. Problems there still need attention", "Może też wpłynąć na inne. Problemy tam nadal wymagają uwagi")), resourceLines(affectedItems(m.affected, m.resources)))
      );
    }
    return el(
      "li",
      "attention-row",
      el("div", "attention-id", el("strong", "", m.reason)),
      el("div", "badge-group", makeBadge("none", m.active ? t("Maintenance now", "Trwają prace") : t("Planned", "Zaplanowane"))),
      details
    );
  }

  function buildSleepRow(host, checks) {
    const last = checks.map((ch) => ch.last_confirmed).filter(Boolean).sort((a, b) => Date.parse(b.measured_at) - Date.parse(a.measured_at))[0];
    const seen = el("div", "attention-meta", t("Last answered ", "Ostatnia odpowiedź: "));
    seen.append(last ? makeTimeEl(last.measured_at, "ago-with-abs") : t("never", "nigdy"), t(" · Ends with the next answer", " · Do następnej odpowiedzi"));
    return el(
      "li",
      "attention-row",
      el("div", "attention-id", resourceLink(host, "resource-link"), el("div", "attention-meta", t("Machine", "Maszyna"))),
      el("div", "badge-group", makeBadge("none", t("Expected sleep", "Oczekiwane uśpienie"))),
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

  function copyLine(c) {
    const kind = { ok: "ok", failed: "stale", waiting: "none", overdue: "problem", missing: "problem" }[c.state];
    const text = el("div", "row-text");
    const copy = el("span", `copy-state copy-${kind}`);
    if (c.last_success_at) {
      copy.append(c.state === "overdue" ? t("No fresh copy. Last one ", "Brak świeżej kopii. Ostatnia: ") : t("Copied ", "Kopia: "), makeTimeEl(c.last_success_at, "ago-with-abs"));
    } else {
      copy.append(c.state === "missing" ? t("Never copied", "Nigdy nie zrobiono kopii") : t("Waiting for the first copy", "Czeka na pierwszą kopię"));
    }
    text.append(el("span", "", c.destination), copy);
    if (c.last_failed_at) {
      text.append(el("span", "attention-unknown", t("The latest run failed ", "Ostatnie zlecenie się nie udało: "), makeTimeEl(c.last_failed_at, "ago-with-abs")));
    }
    const proof = el("span", "attention-meta");
    if (c.proven_at) {
      proof.append(t("Last successful restore test: ", "Ostatnie udane próbne odtworzenie: "), makeTimeEl(c.proven_at, "ago-with-abs"));
    } else if (!c.restore_failed_at) {
      proof.append(t("Restoring was never tested", "Odtworzenia nigdy nie sprawdzono"));
    }
    if (c.restore_failed_at) {
      proof.append(
        c.proven_at ? t(" · A later test failed ", " · Późniejsza próba się nie udała: ") : t("The restore test failed ", "Próbne odtworzenie się nie udało: "),
        makeTimeEl(c.restore_failed_at, "ago-with-abs")
      );
    }
    text.append(proof);
    const icon = el("span", `status-icon status-${kind}`);
    icon.appendChild(createIcon(kind, 16));
    return el("li", "copy-row", icon, text);
  }

  function backupRow(s) {
    const copies = s.sources.flatMap((source) => source.copies);
    const latePlaces = [...new Set(copies.filter((c) => c.state === "overdue" || c.state === "missing").map((c) => c.destination))].join(", ");
    const [kind, status] = {
      none: ["problem", t("Some data has no fresh copy anywhere", "Część danych nie ma nigdzie świeżej kopii")],
      partial: ["problem", t(`No fresh copy in: ${latePlaces}. Fresh elsewhere`, `Brak świeżej kopii w: ${latePlaces}. Gdzie indziej jest świeża`)],
      failed: ["stale", t("Copies are fresh, but the latest run failed", "Kopie są świeże, ale ostatnie zlecenie się nie udało")],
      waiting: ["none", t("Waiting for the first copy", "Czeka na pierwszą kopię")],
      ok: ["ok", t("Fresh in every required place", "Świeża we wszystkich miejscach")],
    }[s.state];
    const unproven = copies.filter((c) => !c.proven_at).length;
    const tested = copies.some((c) => c.proven_at || c.restore_failed_at);
    const proof =
      unproven === 0
        ? ""
        : !tested
        ? t(" · restoring never tested", " · odtworzenia nigdy nie sprawdzono")
        : unproven === copies.length
        ? t(" · no restore test succeeded", " · żadna próba odtworzenia się nie udała")
        : t(" · restoring proven only in part", " · odtworzenie potwierdzone częściowo");
    const icon = el("span", `status-icon status-${kind}`);
    icon.appendChild(createIcon(kind, 18));
    const summary = el(
      "summary",
      "row-link",
      icon,
      el("span", "row-text", el("span", "row-name", s.name), el("span", "row-status", status + proof)),
      el("span", "row-time", s.machine),
      el("span", "row-chevron", "›")
    );
    summary.dataset.resource = `backup:${s.id}`;
    const box = el(
      "details",
      "backup",
      summary,
      s.resource ? resourceLink(s.resource, "resource-link", t("Open service", "Otwórz usługę")) : "",
      ...s.sources.map((source) => el("div", "backup-source", s.sources.length > 1 || source.name !== s.name ? el("p", "impact-title", source.name) : "", el("ul", "rows", ...source.copies.map(copyLine))))
    );
    return keepOpen(box, s.id);
  }

  // Polling rebuilds the list, so an opened row opens again.
  function keepOpen(box, id) {
    box.open = state.openBackups.has(id);
    box.addEventListener("toggle", () => state.openBackups[box.open ? "add" : "delete"](id));
    return box;
  }

  // Services with nothing to say share one row, so the others stand out.
  function healthyBackups(services) {
    const icon = el("span", "status-icon status-ok");
    icon.appendChild(createIcon("ok", 18));
    const name = t(`Services with every copy fresh: ${services.length}`, `Usługi z kompletem świeżych kopii: ${services.length}`);
    const summary = el("summary", "row-link", icon, el("span", "row-text", el("span", "row-name", name)), el("span", "row-time"), el("span", "row-chevron", "›"));
    summary.dataset.resource = "backup:";
    return keepOpen(el("details", "backup", summary, ...services.map(backupRow)), "");
  }

  function backupErrorText(error) {
    switch (error) {
      case "no_token":
        return t("Khnum has no access token for the list.", "Khnum nie ma tokenu dostępu do listy.");
      case "invalid_list":
        return t("The list is incomplete.", "Lista jest niepełna.");
      case "old_list":
        return t("The source returns an old list.", "Źródło zwraca starą listę.");
      default:
        return `${explainOutcome(error)}.`;
    }
  }

  function renderBackups(data) {
    const b = data.backups;
    els.backups.hidden = !b;
    if (!b) return;
    const c = b.counts;
    const summary = [];
    if (b.unknown) {
      summary.push(b.read_at ? t("The current state is unknown. Below is the last one read ", "Nie wiem, jak jest teraz. Poniżej ostatni odczyt: ") : t("The list of backups was never read.", "Listy kopii jeszcze nie odczytano."));
      if (b.read_at) summary.push(makeTimeEl(b.read_at, "ago-with-abs"), ".");
      if (b.error) summary.push(` ${backupErrorText(b.error)}`);
      summary.push(" ");
    }
    if (c.copies > 0) {
      summary.push(
        t(`Fresh: ${c.fresh} of ${c.copies} required copies.`, `Świeże: ${c.fresh} z ${c.copies} wymaganych kopii.`),
        c.unproven > 0 ? t(` Without a successful restore test: ${c.unproven}.`, ` Bez udanego próbnego odtworzenia: ${c.unproven}.`) : ""
      );
    }
    els.backupsSummary.replaceChildren(...summary);
    const filter = $("unproven");
    const visible = b.services.filter(s => !filter.checked || s.sources.some(src => src.copies.some(c => !c.proven_at)));
    els.backupsList.hidden = !visible.length;
    $("no-copies").hidden = visible.length > 0 || !filter.checked;
    const healthy = visible.filter(s => s.state === "ok");
    els.backupsList.replaceChildren(...visible.filter(s => s.state !== "ok").map(backupRow),
      ...(filter.checked ? healthy.map(backupRow) : healthy.length ? [healthyBackups(healthy)] : []));
  }

  const shortRevision = (sha) => (sha ? sha.slice(0, 8) : "");

  // The chosen version, the started one, the containers and real use are four
  // separate facts from two sources. One never stands in for another.
  function deploymentFacts(u) {
    const line = (kind, title, ...content) => {
      const icon = el("span", `status-icon status-${kind}`);
      icon.appendChild(createIcon(kind, 16));
      return el("li", "copy-row", icon, el("div", "row-text", el("span", "", title), el("span", "attention-meta", ...content)));
    };
    const chosen = [shortRevision(u.chosen_revision) || t("unknown", "nieznana")];
    if (u.chosen_at) chosen.push(t(" · chosen ", " · wybrana "), makeTimeEl(u.chosen_at, "ago-with-abs"));
    if (u.frozen) chosen.push(t(" · held at this version", " · wstrzymana na tej wersji"));

    let running = [shortRevision(u.running_revision), t(" · nothing newer waits", " · nic nowszego nie czeka")];
    if (!u.running_revision) running = [t("Not started yet", "Jeszcze nie uruchomiono")];
    else if (u.pending) running = [shortRevision(u.running_revision), t(" · older than the chosen one", " · inna niż wybrana")];
    else if (u.chosen_revision && u.running_revision !== u.chosen_revision) running = [shortRevision(u.running_revision), t(" · the chosen one changes nothing here", " · wybrana nic tu nie zmienia")];
    if (u.failed) running.push(t(" · the latest operation failed", " · ostatnia operacja się nie udała"));

    const [healthKind, health] = {
      healthy: ["ok", t("Healthy", "Działają prawidłowo")],
      degraded: ["problem", t("Not healthy", "Nie działają prawidłowo")],
      unreachable: ["stale", t("Unknown, no contact with the machine", "Nie wiadomo, brak kontaktu z maszyną")],
    }[u.health] || [u.running_revision ? "stale" : "none", t("Unknown", "Nie wiadomo")];
    const seen = u.health_at ? [t(" · seen ", " · odczyt "), makeTimeEl(u.health_at, "ago-with-abs")] : [];

    const r = u.resource && state.resources.get(u.resource);
    const checked = r && r.checks.length > 0;
    const use = checked ? resourceStatus(r) : { kind: "none", text: t("Khnum does not check this", "Khnum tego nie sprawdza") };
    const measured = checked && use.ch.latest ? [t(" · checked ", " · sprawdzone "), makeTimeEl(use.ch.latest.measured_at, "ago-with-abs")] : [];
    return el(
      "ul",
      "rows",
      line("none", t("Chosen version", "Wybrana wersja"), ...chosen),
      line(u.failed ? "stale" : u.pending ? "none" : "ok", t("Started version", "Uruchomiona wersja"), ...running),
      line(healthKind, t("Containers", "Kontenery"), health, ...seen),
      line(use.kind, t("Can it be used", "Czy da się z niej korzystać"), use.text, ...measured)
    );
  }

  function deploymentRow(u) {
    const [kind, status] = {
      degraded: ["problem", t("Containers are not healthy", "Kontenery nie działają prawidłowo")],
      unknown: ["stale", t("Not known whether it runs", "Nie wiem, czy działa")],
      failed: ["stale", u.running_revision ? t("The latest operation failed, containers are healthy", "Ostatnia operacja się nie udała, kontenery działają") : t("Starting it failed", "Uruchomienie się nie udało")],
      pending: ["none", t("The chosen version does not run yet", "Wybrana wersja jeszcze nie działa")],
      ok: ["ok", t("The chosen version runs, containers are healthy", "Działa wybrana wersja, kontenery w porządku")],
    }[u.state];
    const icon = el("span", `status-icon status-${kind}`);
    icon.appendChild(createIcon(kind, 18));
    const summary = el(
      "summary",
      "row-link",
      icon,
      el("span", "row-text", el("span", "row-name", u.name), el("span", "row-status", status)),
      el("span", "row-time", u.machine),
      el("span", "row-chevron", "›")
    );
    summary.dataset.resource = `deployment:${u.id}`;
    const link = u.resource ? el("p", "", resourceLink(u.resource, "resource-link", t("Open the service", "Otwórz usługę"))) : "";
    return keepOpen(el("details", "backup", summary, el("div", "backup-source", deploymentFacts(u), link)), summary.dataset.resource);
  }

  function runningDeployments(units) {
    const icon = el("span", "status-icon status-ok");
    icon.appendChild(createIcon("ok", 18));
    const name = t(`Running the chosen version: ${units.length}`, `Działa wybrana wersja: ${units.length}`);
    const summary = el("summary", "row-link", icon, el("span", "row-text", el("span", "row-name", name)), el("span", "row-time"), el("span", "row-chevron", "›"));
    summary.dataset.resource = "deployment:";
    return keepOpen(el("details", "backup", summary, ...units.map(deploymentRow)), summary.dataset.resource);
  }

  function deploymentsUnknownText(d) {
    if (!d.unknown) return [];
    const text = d.read_at
      ? [t("The current state is unknown. Below is the last one read ", "Nie wiem, jak jest teraz. Poniżej ostatni odczyt: "), makeTimeEl(d.read_at, "ago-with-abs"), "."]
      : [t("The list of deployments was never read.", "Listy wdrożeń jeszcze nie odczytano.")];
    return [...text, d.error ? ` ${backupErrorText(d.error)}` : "", " "];
  }

  function renderDeployments(data) {
    const d = data.deployments;
    els.deployments.hidden = !d;
    if (!d) return;
    els.deploymentsSummary.replaceChildren(
      ...deploymentsUnknownText(d),
      t("Healthy containers do not prove that a service can be used.", "Działające kontenery nie dowodzą, że z usługi da się korzystać.")
    );
    const ok = d.units.filter((u) => u.state === "ok");
    els.deploymentsList.hidden = d.units.length === 0;
    els.deploymentsList.replaceChildren(...d.units.filter((u) => u.state !== "ok").map(deploymentRow), ...(ok.length > 0 ? [runningDeployments(ok)] : []));
  }

  const OPERATIONS_EVERY_MS = 30000;
  const operations = { view: null, missing: false, failed: false, loading: false, at: 0, signature: "", timer: null };
  const operationsShown = () => state.page === "machines" && state.tab === "operations" && !state.selectedResource;

  // Links work only on a successful read that has not expired.
  const operationsCurrent = () => !!operations.view && !operations.failed && !operations.view.unknown && serverNowMs() < Date.parse(operations.view.valid_until);

  // An unchanged list stays as it is, so the reader keeps their place.
  function refreshOperations() {
    const signature = JSON.stringify([operations.failed, operations.missing, operationsCurrent(), operations.view && { ...operations.view, read_at: "", catalog_at: "", valid_until: "" }]);
    if (signature !== operations.signature && state.data && operationsShown()) keepFocus(renderOperations);
    operations.signature = signature;
  }

  // Runs on its own, because the links must expire even when Khnum is away.
  function watchOperations() {
    clearTimeout(operations.timer);
    if (!state.authenticated || !operationsShown()) return;
    const expires = operationsCurrent() ? Date.parse(operations.view.valid_until) - serverNowMs() : Infinity;
    const due = operations.at + OPERATIONS_EVERY_MS - Date.now();
    operations.timer = setTimeout(() => { refreshOperations(); fetchOperations(); }, Math.max(250, Math.min(expires, due)));
  }

  async function fetchOperations() {
    if (operations.loading) return;
    if (Date.now() - operations.at < OPERATIONS_EVERY_MS) { watchOperations(); return; }
    operations.loading = true;
    operations.at = Date.now();
    try {
      const res = await fetch("/api/operations", { credentials: "same-origin", headers: { Accept: "application/json" }, signal: AbortSignal.timeout(FETCH_TIMEOUT_MS) });
      if (!res.ok && res.status !== 404) throw new Error(`HTTP ${res.status}`);
      operations.missing = res.status === 404;
      operations.view = operations.missing ? null : await res.json();
      operations.failed = false;
    } catch {
      operations.failed = true;
    } finally {
      operations.loading = false;
    }
    refreshOperations();
    watchOperations();
  }

  function machineCount(n) {
    const few = n % 10 > 1 && n % 10 < 5 && (n % 100 < 12 || n % 100 > 14);
    return t(n === 1 ? "1 machine" : `${n} machines`, n === 1 ? "1 maszyna" : `${n} ${few ? "maszyny" : "maszyn"}`);
  }

  const hostNames = (hosts) => hosts.map((h) => h.name).join(", ");

  // What one run reaches. A group never passes for a single machine.
  function operationReach(o) {
    if (o.hosts.length > 1) return t(`Whole group: ${machineCount(o.hosts.length)}`, `Cała grupa: ${machineCount(o.hosts.length)}`);
    if (o.hosts.length === 1) return o.hosts[0].name;
    const choices = o.steps.find((s) => s.choices.length)?.choices.length;
    return choices ? t(`One machine of ${choices}, chosen for each run`, `Jedna maszyna z ${choices}, wybierana przy uruchomieniu`) : o.target;
  }

  function blockedText(step) {
    return {
      manual: t("Done by hand, following the runbook", "Czynność ręczna, według instrukcji"),
      shell: t("Terminal only", "Tylko z terminala"),
      check_only: t("This operation only checks", "Ta operacja służy tylko do kontroli"),
      terraform_apply: t("Terminal only: the plan needs a review first", "Tylko z terminala: najpierw trzeba przejrzeć plan"),
      secret_input: t("Terminal only: asks for a secret", "Tylko z terminala: pyta o sekret"),
      local_credentials: t("Terminal only: makes changes with the operator's credentials", "Tylko z terminala: zmienia coś z poświadczeniami operatora"),
      local_input: t("Terminal only: needs a file or value from the operator's computer", "Tylko z terminala: potrzebuje pliku lub wartości z komputera operatora"),
      manual_check: t("Terminal only: a person has to check part of it", "Tylko z terminala: część sprawdza człowiek"),
      incomplete: t("Its catalog entry is incomplete", "Wpis w katalogu jest niepełny"),
      no_hosts: t("No active machine fits", "Żadna aktywna maszyna nie pasuje"),
    }[step.reason] || step.blocked;
  }

  function lastRunLine(o, last) {
    if (!last) return [t("No recorded run", "Brak zapisanych uruchomień")];
    const status = {
      succeeded: t("Last run succeeded", "Ostatnio się udało"),
      failed: t("Last run failed", "Ostatnio się nie udało"),
      queued: t("Waiting to start", "Czeka na start"),
      running: t("Running", "Trwa"),
    }[last.status] || t("The last result is unknown", "Ostatni wynik jest nieznany");
    const line = [status, " · ", makeTimeEl(last.at, "ago-with-abs")];
    if (!last.hosts.length) line.push(t(" · the record names no machines", " · zapis nie podaje maszyn"));
    else if (o.hosts.length > last.hosts.length) line.push(t(` · only ${last.hosts.length} of ${o.hosts.length}: ${hostNames(last.hosts)}`, ` · tylko ${last.hosts.length} z ${o.hosts.length}: ${hostNames(last.hosts)}`));
    else line.push(` · ${hostNames(last.hosts)}`);
    if (last.shared_with) line.push(t(` · possibly another operation with the same playbook: ${last.shared_with.join(", ")}`, ` · być może inna operacja z tym samym playbookiem: ${last.shared_with.join(", ")}`));
    return line;
  }

  // Checks requested from here. They go on without this page, so opening it
  // again shows the same ones.
  const RUNS_EVERY_MS = 2000;
  const runs = { list: [], signature: "", timer: null, sending: "", notice: null };
  const runKey = (operation, mode) => `${operation} ${mode}`;

  function clearRuns() {
    clearTimeout(runs.timer);
    Object.assign(runs, { list: [], signature: "", sending: "", notice: null });
  }

  function redrawRuns() {
    if (state.data && operationsShown()) keepFocus(renderOperations);
  }

  // Keep the identity of an unanswered change across reloads and sign-in.
  // The key binds the rest of the POST. Never replay a different target or revision.
  function changeKey(actor, operation, machine, revision) {
    return "khnum.apply." + JSON.stringify([actor, operation, machine, revision]);
  }

  function acknowledgeChange(key, id) {
    try {
      if (JSON.parse(localStorage.getItem(key))?.id === id) localStorage.removeItem(key);
    } catch { /* The history stays readable even when storage is disabled. */ }
  }

  async function fetchRuns() {
    clearTimeout(runs.timer);
    if (!state.authenticated || !operationsShown()) return;
    try {
      const res = await fetch("/api/operations/runs", { credentials: "same-origin", headers: { Accept: "application/json" }, signal: AbortSignal.timeout(FETCH_TIMEOUT_MS) });
      if (res.status === 401) return showSignIn(t("Your session ended. Sign in again.", "Sesja wygasła. Zaloguj się ponownie."));
      if (!res.ok) return;
      runs.list = (await res.json()).runs;
      for (const run of runs.list) {
        if (run.mode === "apply" && run.initiator === state.data?.capabilities?.actor) {
          acknowledgeChange(changeKey(run.initiator, run.operation, run.machine, run.revision), run.id);
        }
      }
      const signature = JSON.stringify(runs.list);
      if (signature !== runs.signature) redrawRuns();
      runs.signature = signature;
    } catch {
      // The next poll tries again. Khnum follows the check meanwhile.
    } finally {
      clearTimeout(runs.timer);
      if (runs.list.some((r) => r.active)) runs.timer = setTimeout(fetchRuns, RUNS_EVERY_MS);
    }
  }

  async function requestRun(o, step, machine, revision, shownChange) {
    const key = runKey(o.name, step.mode);
    if (runs.sending) return;
    const body = { revision, operation: o.name, mode: step.mode, machine };
    let pending;
    if (step.mode === "apply") {
      try {
        pending = changeKey(state.data.capabilities.actor, o.name, machine, revision);
        // A different tab may have acknowledged or replaced the displayed request.
        // A stale Retry must never become a new Apply.
        if (localStorage.getItem(pending) !== shownChange) {
          runs.notice = null;
          await fetchRuns();
          redrawRuns();
          return;
        }
        if (shownChange === null) {
          body.id = crypto.randomUUID();
          body.expires = new Date(Math.floor(serverNowMs() / 1000) * 1000 + 240000).toISOString();
          localStorage.setItem(pending, JSON.stringify({ id: body.id, expires: body.expires }));
        } else {
          const saved = JSON.parse(shownChange);
          body.id = saved.id;
          body.expires = saved.expires;
        }
      } catch {
        runs.notice = { key, text: t("Could not save the request in this browser. Nothing was sent.", "Nie udało się zapisać zlecenia w przeglądarce. Nic nie wysłano.") };
        redrawRuns();
        return;
      }
    }
    runs.sending = key;
    runs.notice = null;
    redrawRuns();
    try {
      const res = await fetch("/api/operations/runs", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json", Accept: "application/json" },
        body: JSON.stringify(body),
        signal: AbortSignal.timeout(FETCH_TIMEOUT_MS),
      });
      if (res.status === 401) return showSignIn(t("Your session ended. Sign in again.", "Sesja wygasła. Zaloguj się ponownie."));
      if (pending && res.status === 202) {
        const { run } = await res.json();
        if (run.id !== body.id) throw new Error("Unexpected run ID");
        runs.list = [run, ...runs.list.filter((item) => item.id !== run.id)];
        acknowledgeChange(pending, run.id);
      } else if (pending && [400, 409, 410, 429].includes(res.status)) {
        acknowledgeChange(pending, body.id);
      }
      if (res.status === 409) operations.at = 0; // show the new catalog at once
      if (!res.ok) {
        runs.notice = { key, text: {
          403: t("You may not start this operation.", "Nie masz prawa zlecić tej operacji."),
          409: t("Request conflict. Check the catalog and run history.", "Konflikt zlecenia. Sprawdź katalog i historię uruchomień."),
          410: t("The request expired before it was accepted.", "Zlecenie wygasło przed przyjęciem."),
          429: t("Too many operations are running. Nothing was started.", "Trwa już za dużo operacji. Nic nie ruszyło."),
        }[res.status] || t("Check the run history before trying again.", "Sprawdź historię uruchomień przed kolejną próbą.") };
      }
    } catch {
      runs.notice = { key, text: t("The connection broke. If the operation was started, it appears here once Khnum answers.", "Połączenie się zerwało. Jeśli operacja ruszyła, pojawi się tutaj, gdy Khnum odpowie.") };
    } finally {
      runs.sending = "";
    }
    redrawRuns();
    fetchRuns();
    fetchOperations();
  }

  function runText(run) {
    const nothing = t("Nothing ran: ", "Nic nie ruszyło: ");
    const lost = run.error && run.error !== "busy";
    switch (run.status) {
      case "requested":
        if (run.error === "busy") return ["stale", t("The executor is busy. Khnum keeps trying.", "Wykonawca jest zajęty. Khnum próbuje dalej.")];
        return ["stale", lost ? t("No answer, so it is not known yet whether it started. Khnum keeps asking.", "Brak odpowiedzi, więc nie wiadomo jeszcze, czy ruszyła. Khnum pyta dalej.") : t("Sending…", "Wysyłam…")];
      case "queued":
      case "running": {
        const last = run.status === "queued" ? t("Waiting to start", "Czeka na start") : t("Running", "Trwa");
        return ["stale", lost ? t(`No contact with the executor. Last known: ${last}. Khnum keeps asking.`, `Brak kontaktu z wykonawcą. Ostatnio: ${last}. Khnum pyta dalej.`) : `${last}…`];
      }
      case "succeeded":
        if (run.mode === "apply") return ["ok", t("The executor reported success", "Wykonawca zgłosił powodzenie")];
        return ["ok", t("The check passed", "Kontrola przeszła") + (run.mode === "check" && run.changed ? t(` · differences: ${run.changed}`, ` · różnice: ${run.changed}`) : "")];
      case "failed":
        if (run.mode === "apply") return ["problem", t("The executor reported a failure. The change may still be running. Check the machine before trying again.", "Wykonawca zgłosił błąd. Zmiana może jeszcze trwać. Przed kolejną próbą sprawdź stan maszyny.")];
        return ["problem", t("The check failed or was interrupted. The reason is not known here.", "Kontrola nie przeszła albo została przerwana. Przyczyny stąd nie widać.")];
      case "rejected":
      case "refused":
        return ["none", nothing + ({
          revision_changed: t("the catalog has changed, try again", "katalog się zmienił, spróbuj ponownie"),
          catalog_changed: t("the catalog has changed, try again", "katalog się zmienił, spróbuj ponownie"),
          access_revoked: t("Khnum lost its permission", "Khnum stracił uprawnienie"),
          not_granted: t("the executor does not let Khnum start it", "wykonawca nie pozwala Khnumowi jej zlecić"),
          unavailable: t("the executor was busy or did not take it in time", "wykonawca był zajęty albo nie podjął jej na czas"),
          expired: t("the executor did not take it in time", "wykonawca nie podjął jej na czas"),
          not_accepted: t("the request did not arrive in time", "zlecenie nie dotarło na czas"),
        }[run.reason] || t("the executor refused it", "wykonawca odmówił")) + "."];
      default:
        return ["stale", t("The result is unknown. The operation may have run.", "Wynik nieznany. Operacja mogła się wykonać.")];
    }
  }

  function runLine(run, newest) {
    const [kind, text] = runText(run);
    const meta = el("span", "attention-meta", run.machine_name ? `${run.machine_name} · ` : "", makeTimeEl(run.finished_at || run.requested_at, "ago-with-abs"));
    if (!run.initiator.startsWith("oidc:")) meta.append(t(" · started by ", " · zlecenie: "), run.initiator);
    if (run.url) {
      const link = el("a", "", t("In the executor's history ↗", "W historii wykonawcy ↗"));
      link.href = run.url;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.dataset.key = `run ${run.id}`;
      meta.append(" · ", link);
    }
    const line = el("div", "run-line", makeBadge(kind, text), meta);
    // Older runs would only repeat the same current state.
    if (newest && !run.active && !["rejected", "refused"].includes(run.status)) {
      for (const fact of run.state) {
        const now = !fact.outcome ? t("no result yet", "brak wyniku") : explainOutcome(fact.outcome, fact.http_status);
        line.append(el("span", "attention-meta", t("Measured by Khnum: ", "Pomiar Khnuma: "), `${fact.machine} · ${fact.check}: ${now}`,
          ...(fact.measured_at ? [" · ", makeTimeEl(fact.measured_at, "ago")] : []),
          fact.outcome && !fact.current ? t(" · no current data", " · brak świeżych danych") : "",
          fact.outcome && !fact.after_run ? t(" · from before the operation ended", " · sprzed końca operacji") : ""));
      }
      if (!run.state.length) line.append(el("span", "attention-meta", t("Khnum has no measurement of its own to compare.", "Khnum nie ma własnego pomiaru do porównania.")));
    }
    return line;
  }

  function runControls(o, step) {
    const key = runKey(o.name, step.mode);
    const own = runs.list.filter((r) => r.operation === o.name && r.mode === step.mode);
    const box = el("div", "run-box");
    if (step.change_machine && operationsCurrent()) {
      const { revision } = operations.view;
      const machine = step.change_machine;
      const busy = runs.sending === key || own.some((r) => r.active && r.machine === machine);
      let shownChange = null;
      try {
        shownChange = localStorage.getItem(changeKey(state.data.capabilities.actor, o.name, machine, revision));
      } catch { /* Requests require storage before sending. */ }
      const label = shownChange !== null ? t(`Retry on ${machine}`, `Ponów na ${machine}`) : t(`Apply on ${machine}`, `Wykonaj na ${machine}`);
      const button = el("button", "btn btn-secondary", busy ? t("Applying…", "Wykonuję…") : label);
      button.type = "button";
      button.disabled = busy || !state.canApply;
      button.title = state.canApply ? "" : t("This session cannot make changes.", "Ta sesja nie pozwala wprowadzać zmian.");
      button.dataset.key = `run ${key}`;
      button.addEventListener("click", () => requestRun(o, step, machine, revision, shownChange));
      box.append(el("div", "run-start", button));
    } else if (step.request && operationsCurrent()) {
      const { revision } = operations.view; // the one this row shows
      let select;
      if (step.choices.length) {
        select = el("select", "search-input run-machine", ...step.choices.map((h) => { const option = el("option", "", h.name); option.value = h.key; return option; }));
        select.setAttribute("aria-label", t("Machine", "Maszyna"));
        select.dataset.key = `machine ${key}`;
        select.value = state.runMachines.get(key) || step.choices[0].key;
        if (select.selectedIndex < 0) select.selectedIndex = 0;
      }
      const button = el("button", "btn btn-secondary");
      const sync = () => {
        const busy = runs.sending === key || own.some((r) => r.active && (r.machine || "") === (select?.value || ""));
        button.disabled = busy || !state.canRecheck;
        button.textContent = busy ? t("Checking…", "Sprawdzam…") : t("Check now", "Sprawdź teraz");
      };
      button.type = "button";
      button.title = state.canRecheck ? "" : t("This session can only read.", "Ta sesja pozwala tylko czytać.");
      button.dataset.key = `run ${key}`;
      button.addEventListener("click", () => requestRun(o, step, select?.value || "", revision));
      select?.addEventListener("change", () => { state.runMachines.set(key, select.value); sync(); });
      sync();
      box.append(el("div", "run-start", ...(select ? [select] : []), button));
    }
    if (runs.notice?.key === key) box.append(el("p", "attention-meta", runs.notice.text));
    const shown = new Set();
    box.append(...own.slice(0, 5).map((run) => {
      const newest = !shown.has(run.machine);
      shown.add(run.machine);
      return runLine(run, newest);
    }));
    return box.childElementCount ? box : "";
  }

  function operationStep(o, step) {
    const [title, meaning] = {
      check: [t("Check before a change", "Kontrola przed zmianą"), t("Changes nothing. Does not prove that the result works.", "Niczego nie zmienia. Nie dowodzi, że całość działa.")],
      apply: [t("Apply", "Wykonanie"), t("Makes changes.", "Wprowadza zmiany.")],
      verify: [t("Verify the result", "Sprawdzenie skutku"), t("Reads the state afterwards. Changes nothing.", "Odczytuje stan po wykonaniu. Niczego nie zmienia.")],
    }[step.mode];
    const only = step.mode === "check" && !o.steps.some((s) => s.mode === "apply");
    const kind = step.last ? { succeeded: "ok", failed: "problem" }[step.last.status] || "stale" : "none";
    const icon = el("span", `status-icon status-${kind}`);
    icon.appendChild(createIcon(kind, 16));
    let action;
    if (step.url && operationsCurrent()) {
      action = el("a", "resource-link", t("Open to run ↗", "Przejdź do uruchomienia ↗"));
      action.href = step.url;
      action.target = "_blank";
      action.rel = "noopener noreferrer";
      action.dataset.key = `${o.name} ${step.mode}`;
    } else {
      action = el("span", "attention-meta", step.blocked ? t("Blocked here. ", "Stąd zablokowane. ") + blockedText(step) + "."
        : !operationsCurrent() ? t("Not available until the catalog is current.", "Niedostępne, dopóki katalog nie będzie aktualny.") : t("Allowed.", "Dozwolone."));
    }
    return el("li", "copy-row", icon, el("div", "row-text",
      el("span", "", only ? t("Check", "Kontrola") : title),
      el("span", "attention-meta", only ? t("Only reads. Changes nothing.", "Tylko odczytuje. Niczego nie zmienia.") : meaning),
      step.choices.length ? el("span", "attention-meta", t("One of: ", "Jedna z: ") + hostNames(step.choices)) : "",
      el("span", "attention-meta", ...lastRunLine(o, step.last)), action, runControls(o, step)));
  }

  function operationRow(o) {
    const manual = o.executor === "manual";
    const status = [operationReach(o), manual ? t("by hand", "ręcznie") : !o.steps.some((s) => s.mode === "apply") ? t("only checks", "tylko kontrola") : ""].filter(Boolean).join(" · ");
    const last = o.steps.map((s) => s.last?.at).filter(Boolean).sort((a, b) => Date.parse(a) - Date.parse(b)).pop();
    const summary = el("summary", "row-link", el("span", "status-icon", symbol("tune")), el("span", "row-text", el("span", "row-name", o.name), el("span", "row-status", status)),
      el("span", "row-time", last ? makeTimeEl(last, "ago") : t("no history", "brak historii")), el("span", "row-chevron", "›"));
    summary.dataset.resource = `operation:${o.name}`;
    const machines = o.hosts.length
      ? o.hosts.flatMap((h, i) => [i ? ", " : "", h.resource && state.resources.has(h.resource) ? resourceLink(h.resource, "resource-link", h.name) : h.name])
      : [operationReach(o)];
    return keepOpen(el("details", "backup", summary, el("div", "backup-source",
      el("p", "", o.summary),
      el("p", "", o.hosts.length > 1 ? t("Always covers the whole group: ", "Zawsze obejmuje całą grupę: ") : t("Covers: ", "Obejmuje: "), ...machines),
      el("ul", "rows", ...o.steps.map((s) => operationStep(o, s))))), summary.dataset.resource);
  }

  function renderOperations() {
    const { view, missing, failed } = operations;
    $("operations").hidden = missing;
    $("empty-view").hidden = !missing;
    if (missing) { $("empty-view").textContent = t("No data", "Brak danych"); return; }
    const summary = [];
    if (failed) summary.push(t("Couldn't refresh the operations. ", "Nie udało się odświeżyć operacji. "));
    if (!view) summary.push(failed ? "" : t("Loading…", "Wczytuję…"));
    else if (!view.catalog_at) summary.push(t("The catalog was never read. ", "Katalogu jeszcze nie odczytano. "), view.error ? backupErrorText(view.error) : "");
    else {
      if (view.unknown || serverNowMs() >= Date.parse(view.valid_until)) summary.push(t("The catalog is out of date. Below is the one from ", "Katalog jest nieaktualny. Poniżej stan z "), makeTimeEl(view.catalog_at, "ago-with-abs"), ". ", view.error ? backupErrorText(view.error) + " " : "");
      summary.push(view.requests
        ? t("Only explicitly allowed operations can be started here. ", "Stąd zlecisz tylko jawnie dozwolone operacje. ")
        : t("Khnum starts nothing here. ", "Khnum niczego tu nie uruchamia. "));
      summary.push(t("A successful run does not prove that a service works now.", "Udane uruchomienie nie dowodzi, że usługa działa teraz."));
    }
    $("operations-summary").replaceChildren(...summary);
    const words = $("operations-input").value.toLowerCase().split(/\s+/).filter(Boolean);
    const found = (view?.operations || []).filter((o) => {
      const text = [o.name, o.summary, o.target, hostNames(o.hosts), ...o.steps.map((s) => hostNames(s.choices))].join(" ").toLowerCase();
      return words.every((w) => text.includes(w));
    });
    $("operations-note").textContent = view?.operations.length && !found.length ? t("No results", "Brak wyników") : "";
    const rows = (procedure) => found.filter((o) => o.procedure === procedure).map(operationRow);
    const procedures = rows(true);
    if (words.length || !procedures.length) { $("operations-list").replaceChildren(...rows(false), ...procedures); return; }
    const box = el("summary", "row-link", el("span", "status-icon", symbol("tune")), el("span", "row-text", el("span", "row-name", t(`By hand or in a terminal: ${procedures.length}`, `Ręcznie lub z terminala: ${procedures.length}`))), el("span", "row-time"), el("span", "row-chevron", "›"));
    box.dataset.resource = "operation:";
    $("operations-list").replaceChildren(...rows(false), keepOpen(el("details", "backup", box, ...procedures), box.dataset.resource));
  }

  const metrics = window.KhnumMetrics({
    t, el, resourceName, resourceLink, serverNowMs,
    onExpired: () => showSignIn(t("Your session ended. Sign in again.", "Sesja wygasła. Zaloguj się ponownie.")),
  });
  const declaration = window.KhnumDeclaration({
    t, el, section: $("declaration"),
    onExpired: () => showSignIn(t("Your session ended. Sign in again.", "Sesja wygasła. Zaloguj się ponownie.")),
  });
  const declarationShown = () => state.page === "machines" && state.tab === "declaration" && !state.selectedResource && state.data?.capabilities?.declaration;
  const pages = {
    overview: t("Overview", "Przegląd"), machines: t("Machines", "Maszyny"),
    services: t("Services", "Usługi"), checks: t("Checks", "Kontrole"), search: t("Search", "Szukaj"),
  };
  const serviceTabs = { list: pages.services, copies: t("Backups", "Kopie"), versions: t("Deployments", "Wdrożenia") };
  const pageTabs = {
    machines: { list: pages.machines, updates: t("Updates", "Aktualizacje"), operations: t("Operations", "Operacje"), declaration: t("Configuration", "Konfiguracja") },
    services: serviceTabs,
    checks: { list: pages.checks, planned: t("Outages", "Przerwy"), history: t("History", "Historia") },
  };
  const symbols = {
    mail: "M3 5h18v14H3zM3 6l9 7 9-7",
    home: "M3 10l9-7 9 7v11h-7v-7h-4v7H3z",
    spark: "M10 3l2 7 7 2-7 2-2 7-2-7-7-2 7-2zM19 2v6m-3-3h6",
    search: "M17 10a7 7 0 1 1-14 0 7 7 0 0 1 14 0m-2 5 6 6",
    menu: "M4 12h.2M12 12h.2M20 12h.2",
    refresh: "M20 6v5h-5m-11 7v-5h5M4.6 9a8 8 0 0 1 15.1 1.5M19.4 15a8 8 0 0 1-15-1.6",
    overview: "M3 3h7v9H3zM14 3h7v5h-7zM3 16h7v5H3zM14 12h7v9h-7z",
    machines: "M3 3h18v7H3zM3 14h18v7H3zM7 6.5h1M7 17.5h1",
    services: "M2 7l10-5 10 5-10 5ZM2 12l10 5 10-5M2 17l10 5 10-5",
    checks: "M2 12h5l3-9 4.5 18 2.8-9H22",
    pin: "M12 2.5 15 9l7 .8-5.2 4.9 1.5 7-6.3-3.5-6.3 3.5 1.5-7L2 9.8 9 9Z",
    tune: "M4 7h7m4 0h5M4 17h3m4 0h9M15 7a2 2 0 1 1-4 0 2 2 0 0 1 4 0M11 17a2 2 0 1 1-4 0 2 2 0 0 1 4 0",
  };
  function symbol(name) {
    const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("aria-hidden", "true");
    svg.classList.add("symbol");
    const path = document.createElementNS(svg.namespaceURI, "path");
    path.setAttribute("d", symbols[name]);
    svg.append(path);
    return svg;
  }
  for (const button of document.querySelectorAll("[data-icon]")) {
    button.prepend(symbol(button.dataset.icon));
    if (button.dataset.label) {
      if (PL) button.title = button.dataset.label;
      button.setAttribute("aria-label", button.title);
    }
  }

  function readPage() {
    const url = new URL(location.href);
    const page = url.searchParams.get("page");
    state.page = Object.hasOwn(pages, page) ? page : "overview";
    const tab = url.searchParams.get("tab");
    state.tab = Object.hasOwn(pageTabs[state.page] || {}, tab) ? tab : "list";
    const detail = url.searchParams.get("detail");
    state.detail = ["copies", "versions", "upkeep", "deps"].includes(detail) ? detail : "list";
    els.searchInput.value = history.state?.search || "";
  }

  function navigate(page, tab = "list") {
    state.page = page;
    state.tab = tab;
    state.detail = "list";
    els.searchInput.value = "";
    showResource("", true);
    if (page === "search") els.searchInput.focus();
    else if (tab !== "list") $("page-tabs").querySelector('[aria-pressed="true"]')?.focus({ preventScroll: true });
    else $("nav").querySelector('[aria-pressed="true"]')?.focus({ preventScroll: true });
  }

  function tabs(labels, current, onSelect) {
    return Object.entries(labels).map(([id, label]) => {
      const button = el("button", "", label);
      button.dataset.key = id;
      button.setAttribute("aria-pressed", String(current === id));
      button.addEventListener("click", () => onSelect(id));
      return button;
    });
  }

  // Only store overrides. The installation can change its defaults independently.
  const overrides = new Map();
  function pinned(r) {
    if (!overrides.has(r.id)) {
      try {
        const stored = localStorage.getItem("khnum.pin." + r.id);
        if (stored !== null) overrides.set(r.id, stored === "true");
      } catch { /* Use session memory when local storage is unavailable. */ }
    }
    return overrides.get(r.id) ?? r.pinned;
  }
  function pin(r) {
    const button = el("button", "pin", symbol("pin"));
    const label = t("Pin", "Przypnij") + " " + resourceName(r);
    button.title = label;
    button.setAttribute("aria-label", label);
    button.setAttribute("aria-pressed", String(Boolean(pinned(r))));
    button.dataset.key = "pin:" + r.id;
    button.addEventListener("click", () => {
      const value = !pinned(r);
      overrides.set(r.id, value);
      try { localStorage.setItem("khnum.pin." + r.id, String(value)); } catch { /* Session only. */ }
      button.setAttribute("aria-pressed", String(value));
    });
    return button;
  }

  // Feeds can cover services without a configured probe. Join only by stable IDs.
  function indexResources(data) {
    const resources = new Map(data.resources.map((r) => [r.id, { ...r, backups: [] }]));
    function service(entry, id) {
      let key = entry.resource || id;
      while (!entry.resource && resources.has(key) && !resources.get(key).fromFeed) key = "/" + key;
      if (!resources.has(key)) {
        resources.set(key, { id: key, fromFeed: true, name: entry.name, host: entry.host, machine: entry.machine,
          kind: "service", state: "unmonitored", checks: [], backups: [], diagnostics: [],
          depends_on: entry.host ? [entry.host] : [], affected: [], in_scope: false });
      }
      return resources.get(key);
    }
    for (const unit of data.deployments?.units || []) service(unit, "/unit/" + unit.id).unit = unit;
    for (const backup of data.backups?.services || []) {
      const id = backup.unit ? "/unit/" + backup.unit : "/backup/" + backup.id;
      service(backup, id).backups.push(backup);
    }
    return resources;
  }

  function hostName(r) {
    const host = state.resources.get(r.host);
    return host ? resourceName(host) : r.machine || "";
  }
  function serviceSummary(r, tab) {
    const noData = t("No data", "Brak danych");
    if (tab === "copies") {
      if (!r.backups.length) return noData;
      if (state.data.backups.unknown) return t("Unconfirmed", "Niepotwierdzone");
      const copies = r.backups.flatMap((b) => b.sources.flatMap((s) => s.copies));
      const late = copies.filter((c) => ["missing", "overdue"].includes(c.state)).length;
      if (late) return t(`Overdue or missing: ${late}`, `Zaległe lub brakujące: ${late}`);
      if (copies.some((c) => c.restore_failed_at || c.last_failed_at)) return t("Failed attempt", "Nieudana próba");
      const count = copies.filter((c) => c.proven_at).length;
      return t(`Restore tested: ${count}/${copies.length}`, `Po teście odtworzenia: ${count}/${copies.length}`);
    }
    if (tab === "versions") {
      if (!r.unit) return noData;
      if (state.data.deployments.unknown) return t("Unconfirmed", "Niepotwierdzone");
      const status = { ok: t("Running", "Uruchomiona"), pending: t("Pending", "Oczekuje"),
        failed: t("Failed", "Błąd"), unknown: noData, degraded: t("Degraded", "Problem") };
      return [shortRevision(r.unit.running_revision), status[r.unit.state]].filter(Boolean).join(" · ");
    }
    const status = resourceStatus(r);
    const code = status.kind === "ok" && status.ch?.latest?.http_status;
    return [code ? `HTTP ${code}` : status.text, hostName(r)].filter(Boolean).join(" · ");
  }

  function renderPinned() {
    const target = $("pinned");
    const tab = state.favoriteTab || "list";
    const buttons = tabs(serviceTabs, tab, (key) => {
      state.favoriteTab = key;
      keepFocus(renderPinned);
    });
    const all = el("button", "text-btn", t("All ›", "Wszystkie ›"));
    all.dataset.page = "services";
    all.dataset.tab = tab;
    const list = el("div", "favorites");
    for (const r of state.resources.values()) {
      if (r.kind !== "service" || !pinned(r)) continue;
      const mark = tab === "list" ? el("span", "dot status-" + resourceStatus(r).kind) : "";
      const name = resourceName(r);
      const glyph = /mail|poczta/i.test(name) ? "mail" : /home|domowe/i.test(name) ? "home" : /\bAI\b/i.test(name) ? "spark" : "services";
      const link = resourceLink(r.id, "favorite", symbol(glyph),
        el("span", "", el("strong", "", resourceName(r), mark), el("small", "", serviceSummary(r, tab))));
      link.dataset.detail = tab;
      link.href = viewURL(r.id, tab).href;
      list.append(link);
    }
    if (!list.childElementCount) list.append(el("small", "", t("Pin services with the star.", "Przypnij usługi gwiazdką.")));
    target.replaceChildren(el("div", "tabs", ...buttons, all), list);
  }

  function renderBrowse() {
    const page = state.page;
    const all = [...state.resources.values()].sort((a,b) => resourceName(a).localeCompare(resourceName(b), LOCALE));
    const words = els.searchInput.value.toLowerCase().split(/\s+/).filter(Boolean);
    const matches = (r) => {
      const text = [r.id, resourceName(r), hostName(r), r.description, r.unit?.id, ...r.checks.map((c) => c.target.check)].join(" ").toLowerCase();
      return words.every((w) => text.includes(w));
    };
    const list = el("ul", "rows");
    function add(r, indent = false) {
      const suffix = r.kind === "service" ? hostName(r) : r.parent ? resourceName(state.resources.get(r.parent)) : r.description;
      const item = resourceRow(r, [suffix && " · " + suffix, outsideTag(r)].filter(Boolean).join(""));
      if (page === "machines" && state.tab === "list" && r.state === "ok") {
        item.querySelector(".row-status").textContent = suffix || t("Machine", "Maszyna");
        item.querySelector(".row-time").remove();
      }
      item.className = "entry" + (indent ? " child" : "");
      if (r.kind === "service" || r.checks.some(c => c.mount)) item.append(pin(r));
      list.append(item);
    }
    if (page === "machines" && state.tab === "list" && !words.length) {
      const visit = r => {
        add(r, !!r.parent);
        for (const child of all) if (child.parent === r.id) visit(child);
      };
      for (const r of all) if (r.kind === "machine" && !r.parent) visit(r);
    } else {
      for (const r of all.filter(matches)) {
        if (page === "machines" && r.kind !== "machine") continue;
        if (page === "services" && r.kind !== "service") continue;
        if (page === "checks" && !r.checks.length && !unmonitoredEntry(r)) continue;
        if (page === "machines" && state.tab === "updates") {
          if (r.updates) list.append(el("li", "update", resourceLink(r.id, "resource-link"), updateFacts(r.id, r.updates)));
        } else add(r);
      }
    }
    els.browse.hidden = false;
    els.searchNote.textContent = list.childElementCount ? "" : t("No results", "Brak wyników");
    els.browseList.replaceChildren(list);
  }

  function renderTechnicalDetails(r) {
    const rows = [
      ["ID", r.id],
      [t("Machine", "Maszyna"), r.host],
      [t("Installation", "Instalacja"), r.installation],
      [t("Service", "Usługa"), r.service],
    ];
    for (const ch of r.checks) {
      rows.push([t("Check", "Kontrola"), `${ch.target.check} · ${ch.id}`], [t("Source", "Źródło"), ch.source]);
      if (ch.latest) {
        rows.push(
          [t("Result", "Wynik"), ch.latest.http_status ? `${ch.latest.outcome} · HTTP ${ch.latest.http_status}` : ch.latest.outcome],
          [t("Valid until", "Ważny do"), ch.latest.valid_until]
        );
      }
    }
    els.resourceTechList.replaceChildren(...rows.filter(([, value]) => value).flatMap(([label, value]) => [el("dt", "", label), el("dd", "", value)]));
  }

  function updateFacts(id, scan) {
    if (!scan.host) return el("p", "", t("No scan data for this machine.", "Brak danych ze skanu tej maszyny."));
    const facts = [];
    if (scan.checked_at) facts.push(el("p", "", t("Last checked ", "Ostatnia kontrola "), makeTimeEl(scan.checked_at, "ago-with-abs")));
    if (scan.unknown) {
      facts.push(el("p", "attention-unknown", scan.paused
        ? t("Checks paused. Showing the last results.", "Kontrole wstrzymane. Poniżej ostatnie wyniki.")
        : t("Incomplete or outdated scan. Some updates may be missing.", "Skan niepełny lub nieaktualny. Lista może nie obejmować wszystkich aktualizacji.")));
    }
    const count = scan.updates?.length || 0;
    if (count) {
      const list = el("details", "update-list", el("summary", "", t(`Pending updates (${count})`, `Zaległe aktualizacje (${count})`)),
        el("ul", "", ...scan.updates.map((u) => el("li", "", u.component, u.installed ? ` · ${u.installed}` : "", u.candidate ? ` → ${u.candidate}` : ""))));
      list.open = state.openUpdates.has(id);
      list.addEventListener("toggle", () => state.openUpdates[list.open ? "add" : "delete"](id));
      facts.push(list);
    } else if (!scan.unknown) {
      facts.push(el("p", "", t("No pending updates in the checks below.", "Brak zaległych aktualizacji w sprawdzonym zakresie.")));
    }
    facts.push(el("p", "", scan.rebootRequired == null ? t("Restart status unknown.", "Nie wiadomo, czy potrzebny jest restart.")
      : scan.rebootRequired ? (scan.unknown ? t("Last scan indicated a restart was needed.", "Ostatni skan wskazał potrzebę restartu.") : t("Restart required.", "Wymagany restart."))
      : t("No restart required.", "Restart nie jest wymagany.")));
    const gaps = { stale: t("outdated", "wynik nieaktualny"), missing: t("no data", "brak danych"), failed: t("failed", "błąd kontroli"), incomplete: t("incomplete", "niepełny wynik") };
    if (scan.checks?.length) {
      facts.push(el("strong", "", t("Scan coverage", "Zakres skanu")), el("ul", "", ...scan.checks.map((c) =>
        el("li", "", c.name, c.gap ? ` · ${gaps[c.gap] || c.gap}` : "", c.observedAt ? ` · ${formatLocalTime(c.observedAt)}` : ""))));
    } else facts.push(el("p", "", t("Scan coverage unknown.", "Brak informacji o zakresie skanu.")));
    return el("div", "update-facts", ...facts);
  }

  function clearMeasurements() {
    if (state.measurements) metrics.clear();
    state.measurements?.controller?.abort();
    state.measurements = null;
  }

  function measurementStatus(panel) {
    const { data, machine } = panel;
    const sleeping = data.state === "sleeping";
    const stopped = data.state === "stopped";
    const now = Math.max(serverNowMs(), Date.parse(data.now) + Date.now() - panel.receivedAt);
    const stale = !(Date.parse(data.valid_until) > now);
    const parts = [];
    if (sleeping || stopped) {
      parts.push(sleeping ? t("Reported sleep", "Zgłoszono uśpienie") : t("Reported shutdown", "Zgłoszono wyłączenie"));
    } else {
      if (stale) {
        parts.push(machine.sleeps
          ? t("No contact. The machine may be asleep.", "Brak kontaktu. Maszyna może być uśpiona.")
          : t("No contact.", "Brak kontaktu."), " ");
      }
      parts.push(t("Last measurement", "Ostatni pomiar"));
    }
    parts.push(" ", makeTimeEl(data.measured_at, "ago-with-abs"));
    if (Number.isFinite(data.uptime_seconds)) {
      parts.push(t(" · Uptime at measurement: ", " · Czas pracy w chwili pomiaru: "), formatDuration(data.uptime_seconds * 1000));
    }
    panel.status.className = stale && !sleeping && !stopped ? "attention-unknown" : "attention-meta";
    panel.status.replaceChildren(...parts);
    panel.expires = stale ? Infinity : Date.now() + Date.parse(data.valid_until) - now;
  }

  // Each mark represents one reported hour. An empty hour has no mark, even at zero.
  function hourlyTrend(hours, start, key, label, format) {
    const points = [];
    for (const hour of hours) {
      const x = (Date.parse(hour.at) - start) / 3600000;
      const value = hour.values?.[key];
      if (x >= 0 && x < 720 && Number.isFinite(value)) points.push({ x, value });
    }
    if (!points.length) return el("span", "attention-meta", t("No hourly data", "Brak danych godzinowych"));
    const values = points.map((p) => p.value);
    const low = format(Math.min(...values));
    const max = Math.max(...values);
    const high = format(max);
    const ns = "http://www.w3.org/2000/svg";
    const svg = document.createElementNS(ns, "svg");
    svg.setAttribute("viewBox", "0 0 720 32");
    svg.setAttribute("preserveAspectRatio", "none");
    svg.setAttribute("role", "img");
    svg.setAttribute("aria-label", t(
      `${label}, hourly averages, ${points.length} hours, minimum ${low}, maximum ${high}`,
      `${label}, średnie godzinowe, liczba godzin: ${points.length}, minimum ${low}, maksimum ${high}`
    ));
    const marks = document.createElementNS(ns, "path");
    marks.setAttribute("d", points.map(({ x, value }) => `M${x} ${(30 - 28 * value / (max || 1)).toFixed(2)}h1`).join(""));
    if (points.length === 1) {
      marks.setAttribute("vector-effect", "non-scaling-stroke");
      marks.setAttribute("stroke-linecap", "round");
    }
    svg.append(marks);
    return el("div", "hourly-trend", svg, el("span", "attention-meta", t(`max ${high}`, `maks. ${high}`)));
  }

  function renderMeasurements(panel) {
    const { data, machine, card } = panel;
    if (!data.measured_at) {
      card.textContent = t("No measurements yet.", "Nie ma jeszcze pomiarów.");
      return;
    }
    panel.status = el("div");
    measurementStatus(panel);
    const hour = 3600000;
    const end = Math.floor(Date.parse(data.now) / hour) * hour;
    const start = end - 719 * hour;
    const range = new Intl.DateTimeFormat(LOCALE, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
    const values = el("div", "readings");
    const grid = el("div", "measurement-grid",
      el("span", "attention-meta", t("At measurement", "W chwili pomiaru")),
      el("span", "attention-meta", t("Hourly averages · 30 days", "Średnie godzinowe · 30 dni"),
        " · ", range.format(start), " – ", range.format(end))
    );
    function row(key, label, format) {
      const value = data.values?.[key];
      let reading = Number.isFinite(value) ? format(value) : t("Unavailable", "Brak danych");
      if (key === "ram" && Number.isFinite(value) && data.ram_total_bytes > 0) {
        reading += t(" of ", " z ") + formatBytes(data.ram_total_bytes);
      }
      const volume = machine.checks.find(c => c.mount === key && c.latest?.measured_at === data.measured_at)?.latest?.filesystem;
      const amount = key === "ram" ? data.ram_total_bytes : volume?.total_bytes;
      const ratio = key === "cpu" ? value : amount > 0 && Number.isFinite(value)
        ? 100 * (key === "ram" ? value / amount : 1 - value / amount) : null;
      const tile = el("div", "reading", el("span", "", label));
      if (Number.isFinite(ratio)) {
        const bar = el("progress");
        bar.setAttribute("aria-label", key === "cpu" || key === "ram" ? label : t("Used ", "Zajęte ") + key);
        bar.max = 100;
        bar.value = ratio;
        if (volume) tile.append(el("small", "", t("Used ", "Zajęte ") + Math.round(ratio) + "%"));
        tile.append(bar);
      }
      tile.append(el("strong", "", reading));
      values.append(tile);
      grid.append(
        el("div", "measurement-value", label, el("strong", "", reading)),
        hourlyTrend(data.hourly || [], start, key, label, format)
      );
    }
    row("cpu", "CPU", (v) => v.toLocaleString(LOCALE, { maximumFractionDigits: 1 }) + "%");
    row("ram", t("RAM used", "Użycie RAM"), formatBytes);
    const rate = (v) => formatBytes(v) + "/s";
    row("rx", t("Received", "Odbieranie"), rate);
    row("tx", t("Sent", "Wysyłanie"), rate);
    for (const mount of new Set(machine.checks.map((c) => c.mount).filter(Boolean))) {
      row(mount, t(`Free on ${mount}`, `Wolne na ${mount}`), formatBytes);
    }
    const history = el("details", "tech", el("summary", "", t("All hourly averages", "Wszystkie średnie godzinowe")), grid);
    history.open = !!card.querySelector("details[open]");
    const focused = document.activeElement === card.querySelector("summary");
    card.replaceChildren(panel.status, values, history);
    if (focused) history.querySelector("summary").focus({ preventScroll: true });
  }

  async function fetchMeasurements() {
    const panel = state.measurements;
    if (!panel || !state.authenticated) return;
    panel.controller?.abort();
    const controller = new AbortController();
    panel.controller = controller;
    const timeout = setTimeout(() => controller.abort(), FETCH_TIMEOUT_MS);
    const current = () => state.measurements === panel && panel.controller === controller && state.authenticated;
    try {
      const res = await fetch(`/api/resources?host=${encodeURIComponent(panel.machine.host)}`, {
        credentials: "same-origin",
        headers: { Accept: "application/json" },
        signal: controller.signal,
      });
      if (!current()) return;
      if (res.status === 401) {
        showSignIn(t("Your session ended. Sign in again.", "Sesja wygasła. Zaloguj się ponownie."));
        return;
      }
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const data = await res.json();
      if (!current()) return;
      panel.data = data;
      panel.receivedAt = Date.now();
      panel.expires = Infinity;
      renderMeasurements(panel);
      metrics.update(panel.chart, [panel.machine], data);
    } catch {
      if (!current()) return;
      panel.expires = Infinity;
      metrics.clear();
      panel.card.textContent = t("Couldn’t load measurements.", "Nie udało się wczytać pomiarów.");
    } finally {
      clearTimeout(timeout);
    }
  }

  function renderResource(data) {
    const id = state.selectedResource;
    const r = state.resources.get(id);
    els.resource.hidden = false;
    els.resourceTech.hidden = !r;
    els.resourceBack.href = viewURL("").href;
    els.resourceBack.textContent = "← " + pages[state.page];
    if (!r) {
      els.resourceHeading.textContent = t("Not found", "Nie znaleziono");
      els.resourceBadge.replaceChildren();
      els.resourceKind.textContent = id;
      els.resourceBody.replaceChildren();
      return;
    }
    const machine = r.kind === "machine";
    const labels = machine ? { list: t("Resources", "Zasoby"), deps: t("Dependencies", "Zależności"),
      upkeep: t("Maintenance", "Utrzymanie") } : { ...serviceTabs, list: t("Availability", "Dostępność") };
    const detail = Object.hasOwn(labels, state.detail) ? state.detail : "list";
    els.resourceHeading.textContent = resourceName(r);
    els.resourceBadge.replaceChildren(resourceBadge(r));
    if (!machine || r.checks.some(c => c.mount)) els.resourceBadge.append(pin(r));
    const parent = machine ? r.parent : r.host;
    const place = parent ? resourceLink(parent, "resource-link") : resourcePlace(r);
    els.resourceKind.replaceChildren(machine && parent ? "VM · " : "", place, outsideTag(r));
    const block = (title, ...content) => el("div", "subsection", el("h3", "subsection-heading", title), ...content);
    const card = (...content) => el("div", "resource-card", ...content);
    const body = [el("div", "tabs", ...tabs(labels, detail, key => showResource(id, true, key)))];
    const children = [...state.resources.values()].filter(item => item.parent === id);
    const hosted = [...state.resources.values()].filter(item => item.kind === "service" && item.host === id);
    const missing = () => el("p", "muted-note", t("No data", "Brak danych"));
    if (detail === "copies") {
      if (data.backups?.unknown) body.push(el("p", "attention-unknown", t("Backup data unconfirmed", "Dane o kopiach niepotwierdzone")));
      if (!r.backups.length) body.push(missing());
      for (const backup of r.backups) {
        for (const source of backup.sources) body.push(block(source.name, el("ul", "rows", ...source.copies.map(copyLine))));
      }
    } else if (detail === "versions") {
      if (data.deployments?.unknown) body.push(el("p", "attention-unknown", ...deploymentsUnknownText(data.deployments)));
      body.push(r.unit ? card(deploymentFacts(r.unit)) : missing());
    } else if (detail === "upkeep") {
      body.push(block(t("Updates and restart", "Aktualizacje i restart"), r.updates ? card(updateFacts(id, r.updates)) : missing()));
      if (r.sleeps) body.push(block(t("Expected sleep", "Oczekiwane uśpienie"), card(r.sleeps)));
      const windows = data.maintenance.filter(m => m.resources.includes(id));
      if (windows.length) body.push(block(t("Maintenance", "Prace serwisowe"), el("ul", "attention-list", ...windows.map(buildMaintenanceRow))));
    } else if (detail === "list") {
      if (r.description && r.description !== els.resourceKind.textContent) body.push(el("p", "muted-note", r.description));
      if (state.measurements) body.push(state.measurements.card, state.measurements.chart);
      if (children.length) body.push(block(t("Virtual machines", "Maszyny wirtualne"), resourceLines(children)));
      const uncovered = unmonitoredEntry(r);
      if (r.checks.length) body.push(card(...checkDetails(r.checks)));
      if (uncovered || !r.checks.length) body.push(card(uncovered?.reason || t("No probe", "Brak sondy")));
      if (r.diagnostics.length) body.push(diagnosticsBlock(r.diagnostics));
    }
    if (detail === "deps" || (!machine && detail === "list")) {
      if (hosted.length) body.push(block(pages.services, resourceLines(hosted)));
      if (r.depends_on.length) body.push(block(t("Depends on", "Zależy od"), resourceLines(r.depends_on.map(id => ({ id })))));
      const affected = affectedItems(r.affected, [id]).filter(a => !hosted.some(s => s.id === a.id));
      if (affected.length) body.push(block(t("May be affected", "Możliwy wpływ"), resourceLines(affected)));
      if (detail === "deps" && body.length === 1) body.push(missing());
    }
    els.resourceBody.replaceChildren(...body);
    renderTechnicalDetails(r);
  }

  function refreshMetrics() {
    if (state.page !== "overview" || state.selectedResource) return;
    const selected = [...state.resources.values()].filter(r => r.kind === "machine" && pinned(r) && r.checks.some(c => c.mount));
    metrics.update($("metrics"), selected);
    $("pin-hint").hidden = selected.length > 0;
  }

  function renderDetails(data) {
    const page = state.page;
    const tab = state.tab;
    const id = state.selectedResource;
    const selected = state.resources.get(id);
    const active = selected ? (selected.kind === "machine" ? "machines" : "services") : page;
    for (const button of $("nav").children) button.setAttribute("aria-pressed", String(button.dataset.page === active));
    els.app.classList.toggle("compact", page !== "overview" || !!id);
    els.app.classList.toggle("checking", page === "checks" && !id);
    const measured = selected?.kind === "machine" && !["deps", "upkeep"].includes(state.detail) && selected.checks.some(c => c.mount);
    if (!measured || id !== state.measurements?.machine.id) clearMeasurements();
    if (measured && !state.measurements) metrics.clear();
    if (measured) {
      if (!state.measurements) state.measurements = { card: el("div", "resource-card", t("Loading…", "Wczytuję…")), chart: el("div") };
      state.measurements.machine = selected;
    } else if (id || page !== "overview") metrics.clear();
    $("dashboard").hidden = !!id || page !== "overview";
    els.rechecks.hidden = !!id || page !== "checks" || tab !== "history";
    $("empty-view").hidden = true;
    const tabsNode = $("page-tabs");
    tabsNode.hidden = !!id || !pageTabs[page];
    const empty = () => {
      $("empty-view").textContent = t("No data", "Brak danych");
      $("empty-view").hidden = false;
    };
    keepFocus(() => {
      for (const section of [els.attention, els.outside, els.expected, els.backups, els.deployments, $("operations"), $("declaration"), els.browse, els.resource]) section.hidden = true;
      if (id) return renderResource(data);
      if (!tabsNode.hidden) tabsNode.replaceChildren(...tabs(pageTabs[page], tab, key => navigate(page, key)));
      if (!tabsNode.hidden && !data.capabilities?.declaration) tabsNode.querySelector('[data-key="declaration"]')?.remove();
      if (page === "overview") {
        renderAttention(data);
        renderExpected(data);
        renderPinned();
      } else if (page === "services" && tab === "copies") {
        renderBackups(data);
        if (!data.backups) empty();
      } else if (page === "services" && tab === "versions") {
        renderDeployments(data);
        if (!data.deployments) empty();
      } else if (page === "machines" && tab === "operations") {
        renderOperations();
        fetchOperations();
        fetchRuns();
      } else if (page === "machines" && tab === "declaration") {
        if (declarationShown()) declaration.show();
        else empty();
      } else if (page === "checks" && tab === "planned") {
        renderExpected(data);
        if (els.expected.hidden) empty();
      } else if (page === "checks" && tab === "history") {
        els.rechecks.open = true;
      } else {
        if (page === "checks") renderAttention(data);
        renderBrowse();
      }
    });
  }

  function showResource(id, pushHistory, detail = "list") {
    if (pushHistory) history.pushState({ search: els.searchInput.value }, "", viewURL(id, detail));
    state.selectedResource = id;
    state.detail = detail;
    setRecheckFeedback("", false);
    if (!state.data) return;
    renderDetails(state.data);
    refreshMetrics();
    fetchMeasurements();
    (id ? els.resourceHeading : els.verdictHeading).focus({ preventScroll: true });
    window.scrollTo(0, 0);
  }

  // Polling rebuilds the lists, so keyboard focus moves to the same control again.
  function keepFocus(render) {
    const active = document.activeElement;
    const key = (node) => node.dataset.resource || node.dataset.checkId || node.dataset.key;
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



  function isCheckRunning(checkId) {
    if (state.pendingRechecks.has(checkId)) return true;
    return state.rechecks.some((op) => op.check_id === checkId && op.status === "running");
  }

  function makeRecheckButton(checkId) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "btn btn-secondary recheck-btn";
    btn.dataset.checkId = checkId;
    applyRecheckButtonState(btn, checkId);
    btn.addEventListener("click", () => triggerRecheck(checkId));
    return btn;
  }

  function applyRecheckButtonState(btn, checkId) {
    const running = isCheckRunning(checkId);
    btn.disabled = running || !state.canRecheck;
    btn.textContent = running ? t("Checking…", "Sprawdzam…") : t("Check now", "Sprawdź teraz");
    btn.title = state.canRecheck ? "" : t("This session can only read.", "Ta sesja pozwala tylko czytać.");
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

  function opResult(op) {
    if (op.status === "running") return { kind: "stale", text: t("Checking…", "Sprawdzam…") };
    if (op.status === "interrupted") return { kind: "none", text: t("Interrupted", "Przerwane") };
    const kind = op.outcome === "ok" ? "ok" : ["unexpected_status", "unexpected_body", "body_too_large", "certificate_error", "job_failed"].includes(op.outcome) ? "problem" : "unreachable";
    return { kind, text: explainOutcome(op.outcome, op.http_status) };
  }

  function renderRechecks(ops) {
    state.rechecks = Array.isArray(ops) ? ops : [];
    els.rechecks.hidden = !!state.selectedResource || state.page !== "checks" || state.tab !== "history";
    syncRecheckButtons();

    const awaited = state.rechecks.find((op) => op.id === state.awaitedRecheck);
    if (awaited && awaited.status !== "running") {
      state.awaitedRecheck = "";
      setRecheckFeedback(`${t("Checked", "Sprawdzone")}: ${targetName(awaited.target)}. ${opResult(awaited).text}.`, opResult(awaited).kind === "problem");
    }

    const sig = JSON.stringify(state.rechecks);
    if (sig === state.rechecksSignature) {
      return;
    }
    state.rechecksSignature = sig;
    els.rechecksList.replaceChildren(...(state.rechecks.length ? state.rechecks.map(buildRecheckRow) : [el("li", "muted-note", t("No recent checks", "Brak sprawdzeń"))]));
  }

  function buildRecheckRow(op) {
    const { kind, text } = opResult(op);
    // Remote sign-in admits exactly one subject, so its ID means the reader.
    const by = op.initiator.startsWith("oidc:") ? t("you", "Twoje") : op.initiator;
    const meta = el("div", "attention-meta", makeTimeEl(op.measured_at || op.requested_at, "ago-with-abs"), t(" · started by ", " · zlecenie: "), by);
    for (const [key, value] of Object.entries(op.fields || {}).sort(([a], [b]) => a.localeCompare(b))) {
      meta.append(` · ${key}=${value}`);
    }
    return el(
      "li",
      "attention-row",
      el("strong", "", targetName(op.target)),
      makeBadge(kind, text),
      el("div", "attention-details", meta)
    );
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
        showSignIn(t("Your session ended. Sign in again.", "Sesja wygasła. Zaloguj się ponownie."));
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
      setRecheckFeedback(t("This session can only read.", "Ta sesja pozwala tylko czytać."), true);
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
        showSignIn(t("Your session ended. Sign in again.", "Sesja wygasła. Zaloguj się ponownie."));
        return;
      }
      const payload = await res.json().catch(() => ({}));
      if (!res.ok) {
        setRecheckFeedback(payload.error || t(`The check failed (HTTP ${res.status}).`, `Nie udało się sprawdzić (HTTP ${res.status}).`), true);
        return;
      }
      if (payload.operation) {
        const merged = [payload.operation, ...state.rechecks.filter((op) => op.id !== payload.operation.id)].slice(0, 20);
        renderRechecks(merged);
        state.awaitedRecheck = payload.operation.id;
        const started = `${t("Checking", "Sprawdzam")}: ${targetName(payload.operation.target)}…`;
        setRecheckFeedback(started, false);
        scheduleRecheckPoll();
      }
    } catch {
      setRecheckFeedback(t("Can't reach Khnum.", "Nie mogę połączyć się z Khnumem."), true);
    } finally {
      state.pendingRechecks.delete(checkId);
      syncRecheckButtons();
    }
  }

  function renderOverview(data) {
    state.data = data;
    state.canApply = Boolean(data.capabilities?.can_apply);
    state.canRecheck = data.capabilities ? Boolean(data.capabilities.can_recheck) : true;
    state.selectedScope = data.scope.id;
    renderScopes(data.scopes, data.scope.id);

    state.resources = indexResources(data);
    const variant = ["healthy", "expected", "degraded", "incomplete", "empty"].includes(data.verdict) ? data.verdict : "none";
    const iconKind =
      variant === "healthy" ? "ok" : variant === "degraded" ? "problem" : variant === "incomplete" || variant === "expected" ? "stale" : "none";
    const heading = verdictHeadingText(data);
    const summary = verdictSummaryText(data);

    setVerdictBanner(variant, iconKind, heading, summary);
    els.staleDataLabel.hidden = true;

    document.title = `${heading} · Khnum`;
    announceIfChanged(`${heading}: ${summary}`);

    const sig = JSON.stringify({
      capabilities: data.capabilities,
      scope: data.scope,
      verdict: data.verdict,
      counts: data.counts,
      checks: data.checks,
      unmonitored: data.unmonitored,
      resources: data.resources,
      incidents: data.incidents,
      backups: data.backups && { ...data.backups, read_at: data.backups.unknown && data.backups.read_at, observed_at: "" },
      deployments: data.deployments && { ...data.deployments, read_at: data.deployments.unknown && data.deployments.read_at, observed_at: "" },
      maintenance: data.maintenance,
    });
    if (sig !== state.lastSignature) {
      renderDetails(data);
      state.lastSignature = sig;
    }

    refreshMetrics();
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
      els.refreshBtn.setAttribute("aria-busy", "true");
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
        showSignIn(wasAuthed ? t("Your session ended. Sign in again.", "Sesja wygasła. Zaloguj się ponownie.") : "");
        return;
      }

      if (res.status === 404) {
        clearStatusDOM(true);
        showApp();
        state.pollFailed = false;
        state.data = null;
        state.lastSignature = "";
        setVerdictBanner(
          "none",
          "none",
          t("Scope not found", "Nie znaleziono zakresu"),
          t(`The scope "${requestedScope}" is not declared in this configuration.`, `W konfiguracji nie ma zakresu „${requestedScope}”.`)
        );
        els.topbarScope.hidden = false;
        for (const s of [els.resource, els.attention, els.outside, els.expected, els.browse]) {
          s.hidden = true;
        }
        document.title = t("Scope not found · Khnum", "Nie znaleziono zakresu · Khnum");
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
      fetchMeasurements();
      fetchRechecks();
      if (operationsShown()) { fetchOperations(); fetchRuns(); }
      if (declarationShown()) declaration.show();
      updateFreshnessLabel();
      scheduleNextPoll();
    } catch (err) {
      if (controller !== state.abortController) return;
      if (!state.authenticated) {
        showSignIn(t("Can't reach Khnum. Check that it is still running.", "Nie mogę połączyć się z Khnumem. Sprawdź, czy działa."));
        return;
      }
      state.pollFailed = true;
      updateFreshnessLabel();
      if (!state.data) {
        const failed = t("Can't load the status", "Nie mogę wczytać stanu");
        setVerdictBanner("none", "none", failed, t("Check that Khnum is running, then refresh.", "Sprawdź, czy Khnum działa, i odśwież."));
        announceIfChanged(failed);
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
          els.refreshBtn.removeAttribute("aria-busy");
        }
      }
    }
  }

  function switchScope(newScopeId, pushHistory) {
    state.selectedScope = newScopeId;
    if (pushHistory) state.detail = "list";
    state.selectedResource = pushHistory ? "" : readResourceFromURL();
    if (pushHistory) {
      writeScopeToURL(newScopeId, false);
    }
    const label =
      (els.scopeSelect.selectedOptions[0] && els.scopeSelect.selectedOptions[0].textContent) || newScopeId || "scope";
    clearStatusDOM(true);
    if (state.authenticated) {
      setVerdictBanner("none", "none", t(`Loading ${label}…`, `Wczytuję ${label}…`), "");
      updateFreshnessLabel();
      fetchOverview(false);
    }
  }

  // Event listeners
  els.toggleToken.addEventListener("click", () => {
    const showing = els.tokenInput.type === "text";
    els.tokenInput.type = showing ? "password" : "text";
    els.toggleToken.textContent = showing ? t("Show", "Pokaż") : t("Hide", "Ukryj");
    els.toggleToken.setAttribute("aria-pressed", String(!showing));
    els.tokenInput.focus();
  });

  els.signinForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    const token = els.tokenInput.value.trim();
    if (!token) {
      setTokenError(t("Enter the session token.", "Wpisz token sesji."));
      els.tokenInput.focus();
      return;
    }
    clearTokenError();
    els.signinSubmit.disabled = true;
    els.signinSubmit.textContent = t("Signing in…", "Loguję…");

    try {
      const res = await fetch("/session", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json", Accept: "application/json" },
        body: JSON.stringify({ token }),
      });
      if (res.status === 401) {
        setTokenError(t("That token wasn't accepted. Use the token from the current Khnum process.", "Token nie pasuje. Użyj tego, który wypisał działający Khnum."));
        els.tokenInput.select();
        els.tokenInput.focus();
        return;
      }
      if (!res.ok) {
        throw new Error(`HTTP ${res.status}`);
      }
      els.tokenInput.value = "";
      els.tokenInput.type = "password";
      els.toggleToken.textContent = t("Show", "Pokaż");
      els.toggleToken.setAttribute("aria-pressed", "false");
      state.focusVerdictNext = true;
      showApp();
      setVerdictBanner("none", "none", t("Loading…", "Wczytuję…"), "");
      await fetchOverview(false);
    } catch {
      setTokenError(t("Can't reach Khnum. Check that it is still running.", "Nie mogę połączyć się z Khnumem. Sprawdź, czy działa."));
      els.tokenInput.focus();
    } finally {
      els.signinSubmit.disabled = false;
      els.signinSubmit.textContent = t("Sign in", "Zaloguj się");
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
        showSignIn(t("Couldn't confirm sign-out. Try again.", "Nie udało się potwierdzić wylogowania. Spróbuj ponownie."));
        return;
      }
      showSignIn("");
    } catch {
      showSignIn(t("Couldn't confirm sign-out. Try again.", "Nie udało się potwierdzić wylogowania. Spróbuj ponownie."));
    }
  }

  els.signout.addEventListener("click", handleSignOut);

  els.refreshBtn.addEventListener("click", () => {
    if (state.authenticated) {
      fetchOverview(true);
    }
  });

  $("unproven").addEventListener("change", () => { if (state.data) renderBackups(state.data); });
  const options = $("options");
  function menu(open) {
    $("panel-options").hidden = !open;
    options.setAttribute("aria-expanded", String(open));
  }
  options.addEventListener("click", () => menu($("panel-options").hidden));
  document.addEventListener("click", e => { if (!e.target.closest(".tools")) menu(false); });
  document.addEventListener("keydown", e => {
    if (!state.authenticated) return;
    if (e.key === "Escape" && !$("panel-options").hidden) { menu(false); options.focus(); }
    if (e.key === "/" && !e.target.matches("input,select")) { e.preventDefault(); navigate("search"); }
  });
  els.scopeSelect.addEventListener("change", () => {
    menu(false);
    switchScope(els.scopeSelect.value, true);
  });
  els.searchInput.placeholder = t("Machine, service or ID", "Maszyna, usługa lub ID");
  els.searchInput.addEventListener("input", () => {
    history.replaceState({ search: els.searchInput.value }, "", location.href);
    if (state.data) renderBrowse();
  });
  $("operations-input").placeholder = t("Operation or machine", "Operacja lub maszyna");
  $("operations-input").addEventListener("input", () => { if (state.data) renderOperations(); });
  els.app.addEventListener("click", e => {
    const button = e.target.closest("button[data-page]");
    if (button) { navigate(button.dataset.page, button.dataset.tab); return; }
    const link = e.target.closest("a[data-resource], #resource-back");
    if (!link || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    showResource(link.dataset.resource || "", true, link.dataset.detail);
  });
  window.addEventListener("popstate", () => {
    readPage();
    const scope = readScopeFromURL();
    if (!state.authenticated) { state.selectedResource = readResourceFromURL(); state.selectedScope = scope; return; }
    if ((scope || state.data?.scopes[0]?.id) !== state.selectedScope) switchScope(scope, false);
    else showResource(readResourceFromURL(), false, state.detail);
  });
  readPage();


  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible" && state.authenticated && !state.isFetching) {
      fetchOverview(false);
    }
  });

  // Boot
  fetchOverview(false);
})();
