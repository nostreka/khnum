"use strict";

// The machine declaration from Git: the file, a form for the supported fields,
// the preview of an edit and the save.
window.KhnumDeclaration = ({ t, el, section, onExpired }) => {
  const TIMEOUT_MS = 30000; // a preview can read the machine
  const EVERY_MS = 30000;
  const summary = el("p", "muted-note");
  const message = el("p", "recheck-feedback");
  message.setAttribute("role", "status");
  message.hidden = true;
  const followed = el("div");
  const pulls = el("div");
  const list = el("div", "machines");
  const source = el("pre", "code");
  const file = el("details", "tech", el("summary", "", t("Whole file", "Cały plik")), source);
  section.append(summary, message, followed, pulls, list, file);

  let view = null;
  let loading = false;
  let loadedAt = 0;
  let forms = new Map();

  async function request(options) {
    const res = await fetch("/api/declaration", { credentials: "same-origin", signal: AbortSignal.timeout(TIMEOUT_MS), ...options });
    if (res.status === 401) {
      onExpired();
      return null;
    }
    return { status: res.status, ok: res.ok, body: await res.json().catch(() => ({})) };
  }

  const unreachable = () => t("Can't reach Khnum.", "Nie mogę połączyć się z Khnumem.");

  function button(label, className, onClick) {
    const node = el("button", `btn ${className}`, label);
    node.type = "button";
    node.addEventListener("click", onClick);
    return node;
  }

  function input(label, value) {
    const node = el("input", "edit-input");
    node.value = value;
    node.autocomplete = "off";
    node.spellcheck = false;
    node.setAttribute("autocapitalize", "off");
    return { node, label: el("label", "edit-field", el("span", "", label), node) };
  }

  function machineForm(machine, base) {
    const form = el("form", "edit-form");
    const result = el("div", "edit-result");
    result.setAttribute("aria-live", "polite");
    const entry = { machine: machine.machine, dirty: false, busy: false };
    const rows = [];
    let arrays, drives;

    const preview = el("button", "btn btn-primary", t("Show changes", "Pokaż zmiany"));
    const discard = button(t("Discard my changes", "Odrzuć moje zmiany"), "btn-link", () => {
      entry.dirty = false;
      entry.stale = true;
      render();
      forms.get(machine.machine)?.node.querySelector("summary").focus();
      load(true);
    });
    discard.hidden = true;
    const touched = () => {
      entry.dirty = true;
      discard.hidden = false;
      result.replaceChildren();
    };
    form.addEventListener("input", touched);

    if (machine.caddy) {
      const routes = el("div", "edit-routes");
      const add = (route) => {
        const listen = input(t("Listens on", "Nasłuchuje na"), route.listen);
        const upstream = input(t("Sends to", "Przekazuje do"), route.upstream);
        const row = { was: route.was, listen: listen.node, upstream: upstream.node };
        row.node = el("div", "edit-route", listen.label, upstream.label);
        if (view.can_edit) {
          const remove = button(t("Remove", "Usuń"), "btn-link", () => {
            rows.splice(rows.indexOf(row), 1);
            row.node.remove();
            touched();
          });
          remove.setAttribute("aria-label", t(`Remove route ${route.listen || "without an address"}`, `Usuń trasę ${route.listen || "bez adresu"}`));
          row.node.append(remove);
        }
        rows.push(row);
        routes.append(row.node);
        return row;
      };
      machine.caddy.routes.forEach(add);
      form.append(el("h3", "subsection-heading", t("Caddy routes", "Trasy Caddy")), routes);
      if (view.can_edit) form.append(button(t("Add route", "Dodaj trasę"), "btn-secondary", () => {
        add({ listen: "", upstream: "" }).listen.focus();
        touched();
      }));
    }
    if (machine.disk_health) {
      arrays = input(t("Arrays, separated by spaces", "Macierze, oddzielone spacjami"), machine.disk_health.arrays.join(" "));
      drives = input(t("Drives, separated by spaces", "Dyski, oddzielone spacjami"), machine.disk_health.drives.join(" "));
      form.append(el("h3", "subsection-heading", t("Disk health", "Stan dysków")), arrays.label, drives.label);
    }
    if (view.can_edit) form.append(el("div", "edit-actions", preview, discard), result);
    else for (const node of form.querySelectorAll("input")) node.readOnly = true;

    const words = (field) => field.node.value.split(/[\s,]+/).filter(Boolean);
    async function send(saveOn, review) {
      const body = { base, machine: machine.machine };
      if (machine.caddy) body.caddy = { routes: rows.map((r) => ({ was: r.was || "", listen: r.listen.value, upstream: r.upstream.value })) };
      if (machine.disk_health) body.disk_health = { arrays: words(arrays), drives: words(drives) };
      if (saveOn) Object.assign(body, { save_on: saveOn, review });
      entry.busy = true;
      const controls = [...form.querySelectorAll("input, button")].filter((node) => !node.disabled);
      for (const node of controls) node.disabled = true;
      try {
        return await request({ method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
      } catch {
        return { ok: false, body: { error: saveOn
          ? t("No answer from Khnum. Show the changes again to see whether they were saved.", "Khnum nie odpowiedział. Pokaż zmiany jeszcze raz, żeby sprawdzić, czy się zapisały.")
          : unreachable() } };
      } finally {
        for (const node of controls) node.disabled = false;
        entry.busy = false;
      }
    }

    async function show(moved) {
      message.hidden = true;
      result.replaceChildren(el("p", "muted-note", t("Comparing…", "Porównuję…")));
      const answer = await send("");
      if (!answer) return;
      if (!answer.ok) {
        result.replaceChildren(...failure(answer.body));
        return;
      }
      const p = answer.body;
      if (!p.diff) {
        result.replaceChildren(el("p", "muted-note", t("Nothing to save. Git already has these values.", "Nie ma czego zapisywać. W Git są już te wartości.")));
        return;
      }
      async function save(review) {
        const saved = await send(p.revision, review);
        if (!saved) return;
        if (saved.body.moved) { show(true); return; }
        if (!saved.ok || !saved.body.revision) {
          result.replaceChildren(el("p", "field-error", saved.body.error || unreachable()));
          load(true);
          return;
        }
        entry.dirty = false;
        entry.stale = true;
        const id = saved.body.revision.slice(0, 7);
        say(review
          ? t(`Pull request ${id} for ${view.branch}. The branch has not changed.`, `Prośba o scalenie ${id} z ${view.branch}. Gałąź się nie zmieniła.`)
          : t(`Saved to ${view.branch} as ${id}. `, `Zapisano na ${view.branch} jako ${id}. `) + (view.followed?.machine === machine.machine
            ? t("The machine applies routine changes by itself. The result appears below.", "Maszyna sama zastosuje zwykłe zmiany. Wynik pojawi się poniżej.")
            : t("The machine has not changed.", "Maszyna się nie zmieniła.")));
        render();
        await load(true);
      }
      const actions = el("div", "edit-actions",
        button(t("Send for review", "Wyślij do sprawdzenia"), "btn-primary", () => save(true)));
      if (view.can_commit) actions.append(button(t(`Save to ${view.branch}`, `Zapisz na ${view.branch}`), "btn-secondary", () => save(false)));
      const note = moved ? t("Git changed after the preview, so nothing was saved yet. Check the changes again.", "Po podglądzie zmienił się Git, więc nic jeszcze nie zapisano. Sprawdź zmiany jeszcze raz.")
        : p.merged ? t("Git has newer changes. They stay, yours are added to them.", "W Git są nowsze zmiany. Zostają, a Twoje są do nich dołożone.") : "";
      result.replaceChildren(...(note ? [el("p", "", note)] : []),
        el("h3", "subsection-heading", t("Change in the file", "Zmiana w pliku")), diff(p.diff),
        el("h3", "subsection-heading", t("What it means for the machine", "Skutki dla maszyny")), ...effects({ ...p, machine: machine.machine }), actions);
    }
    form.addEventListener("submit", (e) => {
      e.preventDefault();
      if (!entry.busy) show(false);
    });

    const parts = [];
    if (machine.caddy) parts.push(t(`Caddy routes: ${machine.caddy.routes.length}`, `Trasy Caddy: ${machine.caddy.routes.length}`));
    if (machine.disk_health) parts.push(t("Disk health", "Stan dysków"));
    const head = el("summary", "row-link edit-head", el("span", "row-text", el("span", "row-name", machine.machine), el("span", "row-status", parts.join(" · "))), el("span", "row-chevron", "›"));
    entry.node = el("details", "backup", head, form);
    entry.node.open = forms.get(machine.machine)?.node.open || false;
    return entry;
  }

  function failure(body) {
    if (!body.conflicts) return [el("p", "field-error", t("Nothing was saved. ", "Nic nie zapisano. ") + (body.error || t("Khnum could not do it.", "Khnum nie mógł tego zrobić.")))];
    const gone = t("removed", "usunięte");
    return [
      el("p", "field-error", t("Nothing was saved. The same field was changed in Git:", "Nic nie zapisano. To samo pole zmieniono w Git:")),
      el("ul", "edit-list", ...body.conflicts.map((c) => el("li", "", el("strong", "", c.field),
        t(` · before: ${c.base || "none"} · in Git: ${c.git || gone} · yours: ${c.yours || gone}`, ` · przedtem: ${c.base || "brak"} · w Git: ${c.git || gone} · u Ciebie: ${c.yours || gone}`)))),
      el("p", "muted-note", t("Enter the value from Git to keep it, or discard your changes and start from the current file.", "Wpisz wartość z Git, żeby ją zachować, albo odrzuć swoje zmiany i zacznij od aktualnego pliku.")),
    ];
  }

  function diff(text) {
    return el("pre", "code", ...text.replace(/\n$/, "").split("\n").map((line) =>
      el("span", { "+": "diff-add", "-": "diff-remove", "@": "diff-at" }[line[0]] || "", line + "\n")));
  }

  const decision = {
    create: t("will be created", "powstanie"),
    update: t("will be changed", "zmieni się"),
    restore: t("the local change will be undone", "ręczna zmiana zostanie cofnięta"),
    ignored: t("left alone, as the policy says", "pominięte zgodnie z polityką"),
    affects_ignored: t("blocked: would also affect something the policy leaves alone", "zablokowane: wpłynęłoby też na coś, co polityka każe pomijać"),
    loads_ignored: t("blocked: would load a waiting edit of a unit that the policy leaves alone", "zablokowane: wczytałoby oczekującą zmianę jednostki, którą polityka każe pomijać"),
    drift: t("blocked: changed outside Khnum", "zablokowane: zmienione poza Khnumem"),
    adoption_required: t("blocked: already exists and was not taken over", "zablokowane: już istnieje i nie zostało przejęte"),
    adoption_mismatch: t("blocked: changed since the takeover was agreed", "zablokowane: zmieniło się od zgody na przejęcie"),
    owner_unknown: t("blocked: belongs to another role", "zablokowane: należy do innej roli"),
    unknown: t("blocked: could not be checked", "zablokowane: nie udało się sprawdzić"),
    "unknown effect": t("blocked: unknown effect", "zablokowane: nieznany skutek"),
    window: t("needs a maintenance window", "wymaga okna serwisowego"),
    approval: t("needs approval", "wymaga zgody"),
    hold: t("on hold", "wstrzymano"),
    reject: t("change rejected", "odrzucono zmianę"),
    cancel: t("start cancelled", "anulowano wykonanie"),
    approval_revoked: t("the approver no longer has this permission", "osoba zatwierdzająca utraciła to uprawnienie"),
    approval_used: t("approval already used", "zgoda została już wykorzystana"),
    approval_outside_interval: t("outside the approval period", "poza okresem ważności zgody"),
  };

  // Saved, applied and working are three separate facts.
  function outcome(f) {
    const at = (time) => new Date(time).toLocaleString(document.documentElement.lang, { dateStyle: "short", timeStyle: "short" });
    const states = {
      in_place: t("Matches the branch", "Zgodne z gałęzią"),
      pending: t("Not finished yet", "Jeszcze nieskończone"),
      waiting: t("Waits", "Czeka"),
      blocked: t("Blocked", "Wstrzymane"),
      failed: t("Failed", "Nie udało się"),
      unknown: t("Result unknown, check the machine", "Wynik nieznany, sprawdź maszynę"),
    };
    const health = {
      ok: t("Works", "Działa"),
      failing: t("Problem", "Problem"),
      unknown: t("Not confirmed", "Niepotwierdzone"),
    };
    const names = { caddy: "Caddy", disk_health: t("Disk health", "Stan dysków") };
    const reason = (text) => {
      const cut = text.lastIndexOf(": ");
      const known = decision[text.slice(cut < 0 ? 0 : cut + 2)];
      return known ? (cut < 0 ? known : `${text.slice(0, cut)} · ${known}`) : text;
    };
    const details = (items) => items?.length ? [el("ul", "edit-list", ...items.map((text) => el("li", "", text)))] : [];
    const head = el("p", "muted-note", f.revision === view.revision
      ? t(`Read the latest commit. Last checked ${at(f.checked_at)}.`, `Maszyna zna najnowszy zapis. Ostatnio sprawdzona ${at(f.checked_at)}.`)
      : f.revision ? t(`Has not read ${view.revision.slice(0, 7)} yet. Last checked ${at(f.checked_at)} at ${f.revision.slice(0, 7)}.`, `Maszyna nie odczytała jeszcze ${view.revision.slice(0, 7)}. Ostatnio sprawdzona ${at(f.checked_at)} przy ${f.revision.slice(0, 7)}.`)
        : t("Has not read the branch yet.", "Maszyna nie odczytała jeszcze gałęzi."));
    return [
      el("h3", "subsection-heading", f.machine ? t(`Applied on ${f.machine}`, `Wykonanie na ${f.machine}`) : t("Applied", "Wykonanie")), head,
      ...(f.problem ? [el("p", "field-error", f.problem)] : []),
      ...(f.roles || []).flatMap((r) => [
        el("p", "", el("strong", "", names[r.role] || r.role),
          ` · ${states[r.state] || r.state}${t(" since ", " od ")}${at(r.since)}`,
          r.attempt ? el("span", "muted-note", t(` · last attempt ${at(r.attempted_at)}`, ` · ostatnia próba ${at(r.attempted_at)}`)) : ""),
        ...details((r.reasons || []).concat((r.ignored || []).map((target) => `${target}: ignored`)).map(reason)),
        ...(r.health ? [el("p", "", t("Health", "Kondycja"), ` · ${health[r.health] || r.health}`), ...details(r.problems)] : []),
      ]),
    ];
  }

  function effects(p) {
    const items = p.effects.map((e) => ({
      listener: !e.from ? t(`Opens ${e.name} and sends requests to ${e.to}`, `Otwiera ${e.name} i przekazuje żądania do ${e.to}`)
        : !e.to ? t(`Closes ${e.name}, which sends requests to ${e.from}`, `Zamyka ${e.name}, które przekazuje żądania do ${e.from}`)
        : t(`${e.name} sends requests to ${e.to} instead of ${e.from}`, `${e.name} przekazuje żądania do ${e.to} zamiast ${e.from}`),
      devices: t(`Checks ${e.to} instead of ${e.from}`, `Sprawdza ${e.to} zamiast ${e.from}`),
      file: t(`Replaces ${e.name}`, `Podmienia ${e.name}`),
      reload: t("Reloads Caddy", "Przeładowuje Caddy"),
    }[e.kind] || e.name));
    const out = [el("ul", "edit-list", ...items.map((text) => el("li", "", text)))];
    if (p.effects.some((e) => e.risk !== "routine")) out.push(el("p", "", t("This can disrupt services on the machine.", "To może zakłócić działanie usług na maszynie.")));
    if (!p.live) out.push(el("p", "muted-note", t("Based on the declaration alone. Khnum runs on another machine and did not read this one.", "Na podstawie samej deklaracji. Khnum działa na innej maszynie i nie odczytał stanu tej.")));
    else {
      const open = p.live.filter((x) => x.decision !== "unchanged");
      out.push(el("h3", "subsection-heading", t("Compared with this machine now", "W porównaniu z obecnym stanem maszyny")),
        open.length ? el("ul", "edit-list", ...open.map((x) => el("li", "", el("strong", "", x.target), ` · ${decision[x.decision] || x.decision}`)))
          : el("p", "", t("The machine already matches.", "Maszyna już jest zgodna.")));
    }
    out.push(el("p", "muted-note", view.followed?.machine === p.machine
      ? t("After a save to the branch the machine applies routine changes by itself. Others need a window or approval.", "Po zapisie na gałęzi maszyna sama zastosuje zwykłe zmiany. Pozostałe wymagają okna lub zgody.")
      : t("Saving changes only the file in Git.", "Zapis zmienia tylko plik w Git.")));
    return out;
  }

  function say(text, failed) {
    message.hidden = !text;
    message.textContent = text;
    message.classList.toggle("field-error", !!failed);
  }

  async function load(now) {
    if (loading || !now && Date.now() - loadedAt < EVERY_MS) return;
    loading = true;
    loadedAt = Date.now();
    try {
      const answer = await request({ headers: { Accept: "application/json" } });
      if (!answer) return;
      if (!answer.ok) {
        say(answer.body.error || unreachable(), true);
        return;
      }
      if (message.classList.contains("field-error")) say("");
      view = answer.body;
      render();
    } catch {
      say(unreachable(), true);
    } finally {
      loading = false;
    }
  }

  function render() {
    summary.replaceChildren(`${view.path} · ${view.branch} · ${view.revision.slice(0, 7)}`);
    if (view.unknown.length) summary.append(el("br"), t("Not known to this version, so they stay as they are: ", "Tych wpisów ta wersja nie zna, więc zostają bez zmian: ") + view.unknown.join(", "));
    if (!view.can_edit) summary.append(el("br"), t("This session can only read.", "Ta sesja pozwala tylko czytać."));
    const states = {
      pending: t("Waiting for review", "Czeka na sprawdzenie"),
      approved: t("Approved", "Zaakceptowano"),
      rejected: t("Rejected", "Odrzucono"),
      merged: t("Merged", "Scalono"),
      unknown: t("Unknown review result", "Nieznany wynik sprawdzenia"),
    };
    followed.replaceChildren(...(view.followed ? outcome(view.followed) : []));
    pulls.replaceChildren();
    if (view.pulls?.length) pulls.append(el("h3", "subsection-heading", t("Recent pull requests", "Ostatnie prośby o scalenie")),
      el("ul", "edit-list", ...view.pulls.map((p) => el("li", "", el("strong", "", states[p.review]),
        ` · ${p.subject} · ${p.actor} · ${p.base.slice(0, 7)} → ${p.revision.slice(0, 7)}`))));
    source.textContent = view.text;
    const next = new Map();
    for (const machine of view.machines) {
      const old = forms.get(machine.machine);
      // A form with changes keeps them and the revision it was opened on.
      next.set(machine.machine, old && (old.dirty || old.busy || old.revision === view.revision && !old.stale) ? old : Object.assign(machineForm(machine, view.revision), { revision: view.revision }));
    }
    for (const [id, old] of forms) if (old.dirty && !next.has(id)) next.set(id, old);
    forms = next;
    const nodes = [...forms.values()].map((f) => f.node);
    if (nodes.length !== list.children.length || nodes.some((node, i) => node !== list.children[i])) list.replaceChildren(...nodes);
  }

  window.addEventListener("beforeunload", (e) => {
    if ([...forms.values()].some((f) => f.dirty)) e.preventDefault();
  });

  return {
    show() {
      section.hidden = false;
      load();
    },
    clear() {
      section.hidden = true;
      view = null;
      loadedAt = 0;
      forms = new Map();
      followed.replaceChildren();
      pulls.replaceChildren();
      list.replaceChildren();
      source.textContent = "";
      summary.textContent = "";
      say("");
    },
  };
};
