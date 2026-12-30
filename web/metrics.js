"use strict";

window.KhnumMetrics = function ({ t, el, resourceName, resourceLink, serverNowMs, onExpired }) {

  const hour = 3600000;
  const unconfirmedAfter = 15000;
  const locale = document.documentElement.lang;
  const clock = new Intl.DateTimeFormat(locale, { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
  const date = new Intl.DateTimeFormat(locale, { day: "2-digit", month: "2-digit" });
  const palette = ["var(--fire)", "var(--blue)", "#9981d0", "#118d85"];
  const cpu = el("button", "", "CPU");
  const ram = el("button", "", "RAM");
  const period = el("select");
  period.setAttribute("aria-label", t("History", "Historia"));
  for (const [hours, label] of [[24, t("24 hours", "24 godz.")], [168, t("7 days", "7 dni")], [720, t("30 days", "30 dni")]]) {
    const option = el("option", "", label);
    option.value = hours;
    period.append(option);
  }
  const legend = el("div", "km-legend");
  const chart = el("div", "km-chart");
  const note = el("div", "km-note");
  const root = el("div", "km", el("div", "km-controls", cpu, ram, period), legend, chart, note);
  let hosts = [];
  let compact = false;
  let metric = "cpu";
  let start, end, selected, expiry, controller;

  function svg(tag, attributes) {
    const node = document.createElementNS("http://www.w3.org/2000/svg", tag);
    for (const [name, value] of Object.entries(attributes)) node.setAttribute(name, value);
    return node;
  }

  function dot(color) {
    const icon = svg("svg", { width: 10, height: 10, "aria-hidden": true });
    icon.append(svg("circle", { cx: 5, cy: 5, r: 5, fill: color }));
    return icon;
  }

  function percent(value, total = 100) {
    if (Number.isFinite(value) && Number.isFinite(total) && total > 0 && value >= 0 && value <= total) {
      return 100 * value / total;
    }
  }

  function reading(data, values, key) {
    if (key === "cpu") return percent(values?.cpu);
    if (data.ram_total_bytes) return percent(values?.ram, data.ram_total_bytes);
  }

  function pct(value) {
    return value == null ? "—" : value > 0 && value < 0.5 ? "<1%" : Math.round(value) + "%";
  }

  function diskReading(resource, now) {
    let max, mount;
    for (const check of resource.checks) {
      const fs = check.latest?.filesystem;
      if (!check.mount || !fs || check.gap || !(Date.parse(check.latest.valid_until) > now)) continue;
      const available = percent(fs.available_bytes, fs.total_bytes);
      if (available != null && (max == null || 100 - available > max)) {
        max = 100 - available;
        mount = check.mount;
      }
    }
    const disk = el("span", "", t("Disk ", "Dysk "), el("b", "", pct(max)));
    if (mount) disk.title = mount;
    return disk;
  }

  function status({ data, resource, failed, received }, now) {
    if (failed || Date.now() - received >= unconfirmedAfter) return t("Unconfirmed", "Niepotwierdzone");
    if (!data) return t("Loading…", "Wczytywanie…");
    if (!data.measured_at) return t("No measurements", "Brak pomiarów");
    if (data.state === "sleeping") return t("Reported sleep", "Zgłoszono uśpienie");
    if (data.state === "stopped") return t("Reported shutdown", "Zgłoszono wyłączenie");
    if (!(Date.parse(data.valid_until) > now)) return resource.sleeps
      ? t("No contact · possibly asleep", "Brak kontaktu · możliwe uśpienie")
      : t("No contact", "Brak kontaktu");
    return "";
  }

  function renderHost(host, now) {
    const { data, link, resource, color } = host;
    const name = el("span", "km-name", dot(color), resourceName(resource));
    const arrow = svg("svg", { viewBox: "0 0 24 24", "aria-hidden": true, class: "km-arrow" });
    arrow.append(svg("path", { d: "M5 19 18 6M6 6h12v12" }));
    name.append(arrow);
    link.replaceChildren(name);
    if (host.status) {
      link.append(el("small", "", host.status));
      return;
    }
    const other = metric === "cpu" ? "ram" : "cpu";
    const value = pct(reading(data, data.values, metric));
    const main = el("strong", "", value.replace("%", ""));
    if (value.endsWith("%")) main.append(el("span", "", "%"));
    link.append(main, el("small", "",
      el("span", "", other.toUpperCase() + " ", el("b", "", pct(reading(data, data.values, other)))),
      diskReading(resource, now)));
  }

  const graph = svg("svg", { viewBox: "0 0 1000 100", preserveAspectRatio: "none", "aria-hidden": true });
  const cursor = svg("line", { y1: 0, y2: 100, class: "km-cursor" });
  const tip = el("div", "km-tip");
  tip.setAttribute("aria-hidden", "true");
  const ticks = el("div", "km-ticks");
  const grid = el("div", "km-grid");
  for (const y of [100, 75, 50, 25, 0]) grid.append(el("div", "", el("span", "", y + "%")));
  chart.append(grid, graph, ticks, tip);
  chart.tabIndex = 0;
  chart.setAttribute("role", "slider");
  chart.setAttribute("aria-valuemin", "0");

  function draw(host) {
    const { data, color } = host;
    const points = new Map();
    for (const sample of data?.hourly || []) {
      const i = (Date.parse(sample.at) - start) / hour;
      const value = reading(data, sample.values, metric);
      if (Number.isInteger(i) && i >= 0 && i <= end && value != null) points.set(i, value);
    }
    host.points = points;
    if (!points.size) return;
    let path = "";
    const step = 1000 / end;
    for (const [i, value] of points) {
      const x = step * i, y = 100 - value;
      // A zero-length round stroke keeps a lone hour visible between gaps.
      if (!points.has(i - 1)) path += `M${x} ${y}h0`;
      else path += `C${x - 0.75 * step} ${100 - points.get(i - 1)},${x - 0.25 * step} ${y},${x} ${y}`;
    }
    graph.append(svg("path", { d: path, stroke: color }));
  }

  function inspect(index) {
    selected = index == null ? null : Math.max(0, Math.min(end, index));
    const i = selected ?? end;
    const time = start + i * hour;
    const label = `${date.format(time)} ${clock.format(time)}`;
    tip.replaceChildren(label);
    const summary = [label];
    for (const host of hosts) {
      const text = `${resourceName(host.resource)} ${pct(host.points.get(i))}`;
      tip.append(el("div", "", dot(host.color), text));
      summary.push(text);
    }
    chart.setAttribute("aria-valuenow", i);
    chart.setAttribute("aria-valuetext", summary.join(", "));
    tip.hidden = selected == null;
    cursor.remove();
    if (tip.hidden) return;
    tip.classList.toggle("km-left", i > end / 2);
    cursor.setAttribute("x1", 1000 * i / end);
    cursor.setAttribute("x2", 1000 * i / end);
    graph.append(cursor);
  }

  function hover(event) {
    const rect = chart.getBoundingClientRect();
    if (rect.width) inspect(Math.round(end * (event.clientX - rect.left) / rect.width));
  }
  chart.onpointerdown = chart.onpointermove = hover;
  chart.onpointerleave = chart.onblur = () => inspect(null);
  chart.onkeydown = (event) => {
    const i = selected ?? end;
    const keys = { ArrowLeft: i - 1, ArrowDown: i - 1, ArrowRight: i + 1, ArrowUp: i + 1, Home: 0, End: end, Escape: null };
    if (!Object.hasOwn(keys, event.key)) return;
    event.preventDefault();
    inspect(keys[event.key]);
  };

  function render() {
    clearTimeout(expiry);
    let now = serverNowMs();
    for (const host of hosts) {
      if (host.data?.now) now = Math.max(now, Date.parse(host.data.now) + Date.now() - host.received);
    }
    start = (Math.floor(now / hour) - Number(period.value) + 1) * hour;
    end = Number(period.value) - 1;
    cpu.setAttribute("aria-pressed", metric === "cpu");
    ram.setAttribute("aria-pressed", metric === "ram");
    chart.setAttribute("aria-valuemax", end);
    chart.setAttribute("aria-label", t("Hourly averages", "Średnie godzinowe") + " · " + metric.toUpperCase());
    graph.replaceChildren();
    let next = Infinity;
    for (const host of hosts) {
      host.status = status(host, now);
      if (!compact) renderHost(host, now);
      draw(host);
      if (!host.received || host.failed) continue;
      const remaining = host.received + unconfirmedAfter - Date.now();
      if (remaining > 0) next = Math.min(next, remaining);
      for (const until of [host.data.valid_until, ...host.resource.checks.map((c) => c.latest?.valid_until)]) {
        const ms = Date.parse(until) - now;
        if (ms > 0) next = Math.min(next, ms);
      }
    }
    if (Number.isFinite(next)) expiry = setTimeout(render, next);
    chart.hidden = !hosts.some((h) => h.points.size);
    const messages = [];
    if (compact && hosts[0].status) messages.push(hosts[0].status);
    if (chart.hidden) {
      if (hosts.some((h) => !h.status)) messages.push(t("No hourly data", "Brak danych godzinowych"));
    } else {
      ticks.replaceChildren(...[0, 1, 2, 3, 4].map((i) => {
        const at = start + Math.round(end * i / 4) * hour;
        return el("span", "", (end < 24 ? clock : date).format(at));
      }));
      inspect(selected);
      if (metric === "ram") messages.push(t("Hourly averages as a share of the latest RAM capacity.", "Średnie godzinowe w procentach ostatniej zgłoszonej pojemności RAM."));
    }
    note.textContent = messages.join(" · ");
  }

  cpu.type = ram.type = "button";
  cpu.onclick = () => { metric = "cpu"; render(); };
  ram.onclick = () => { metric = "ram"; render(); };
  period.onchange = () => { selected = null; render(); };

  function clear() {
    controller?.abort();
    controller = null;
    clearTimeout(expiry);
    root.remove();
    hosts = [];
    selected = null;
    legend.replaceChildren();
    graph.replaceChildren();
    tip.replaceChildren();
    chart.removeAttribute("aria-valuetext");
    note.textContent = "";
  }

  async function refresh(host, signal) {
    try {
      const res = await fetch(`/api/resources?host=${encodeURIComponent(host.resource.host)}`, {
        credentials: "same-origin", mode: "same-origin", cache: "no-store", redirect: "error",
        headers: { Accept: "application/json" }, signal,
      });
      if (signal.aborted) return;
      if (res.status === 401) return onExpired();
      if (!res.ok) throw new Error();
      const data = await res.json();
      if (signal.aborted) return;
      if (data.measured_at && !Number.isFinite(Date.parse(data.now))) throw new Error();
      host.data = data;
      host.received = Date.now();
      host.failed = false;
    } catch {
      host.failed = true;
    }
  }

  async function update(container, resources, reading) {
    const detail = !!reading;
    if (!resources.length) return clear();
    if (root.parentNode !== container || compact !== detail || hosts.length !== resources.length ||
        hosts.some((h, i) => h.resource.id !== resources[i].id || h.resource.host !== resources[i].host)) {
      clear();
      compact = detail;
      hosts = resources.map((resource, i) => ({
        resource, color: palette[i] || `hsl(${(i * 137 + 88) % 360} 58% 47%)`,
        link: compact ? null : resourceLink(resource.id, "km-host"),
      }));
      if (!compact) legend.append(...hosts.map((h) => h.link));
      container.replaceChildren(root);
    } else {
      hosts.forEach((h, i) => { h.resource = resources[i]; });
    }
    if (detail) {
      hosts[0].data = reading;
      hosts[0].received = Date.now();
      render();
      return;
    }
    render();
    if (controller) return;
    const current = new AbortController();
    controller = current;
    const timer = setTimeout(() => current.abort(), 4000);
    await Promise.all(hosts.map((host) => refresh(host, current.signal)));
    clearTimeout(timer);
    if (controller !== current) return;
    controller = null;
    render();
  }

  return { update, clear };
};
