"use strict";
const $ = (selector, root = document) => root.querySelector(selector);
const controls = [...document.querySelectorAll("[data-period]")];
const views = new Map();
let range = new URLSearchParams(location.search).get("range");
if (!controls.some((btn) => btn.dataset.period === range)) range = "24h";
let data, request, signature, timer;
const number = (n, digits = 1) =>
  n == null ? "—" : n.toLocaleString("en-US", { maximumFractionDigits: digits });
function units(n) {
  if (n == null) return ["—", ""];
  const i = Math.min(5, Math.floor(Math.log2(Math.max(1, n)) / 10));
  return [number(n / 1024 ** i, i ? 2 : 0), ["B", "KiB", "MiB", "GiB", "TiB", "PiB"][i]];
}
function volume(n) {
  return units(n).join(" ").trim();
}
function duration(n) {
  if (n == null) return "—";
  const days = Math.floor(n / 86400);
  return (
    (days ? days + "d " : "") + Math.floor((n / 3600) % 24) + "h " + Math.floor((n / 60) % 60) + "m"
  );
}
const dates = new Map();
function format(t, type) {
  if (t == null) return "Waiting for sample";
  const hm = { hour: "2-digit", minute: "2-digit", hourCycle: "h23" };
  const md = { month: "short", day: "numeric" };
  const options = {
    clock: { ...hm, second: "2-digit" },
    hour: hm,
    day: md,
    date: { ...md, year: "numeric" },
    full: { ...md, ...hm, second: "2-digit", timeZoneName: "shortOffset" },
  };
  if (!dates.has(type))
    dates.set(type, new Intl.DateTimeFormat("en-GB", { timeZone: data.timezone, ...options[type] }));
  return dates.get(type).format(t * 1000);
}

function makeSection(source, index) {
  const isTotal = index === -1;
  function create(template, target) {
    const item = $(template).content.firstElementChild.cloneNode(true);
    item.classList.add(isTotal ? "combined" : "source" + (index % 4));
    const title = $("h3", item);
    const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("aria-hidden", "true");
    const path = document.createElementNS(svg.namespaceURI, "path");
    path.setAttribute(
      "d",
      isTotal ? "M3 12h4l3-8 4 16 3-10 2 2h2" : "m3 8 9-5 9 5-9 5zM3 12l9 5 9-5M3 16l9 5 9-5",
    );
    path.setAttribute("fill", "none");
    path.setAttribute("stroke", "currentColor");
    path.setAttribute("stroke-width", "2");
    path.setAttribute("stroke-linejoin", "round");
    path.setAttribute("stroke-linecap", "round");
    svg.append(path);
    title.append(svg, source.label);
    $(target).append(item);
    return item;
  }
  const card = create("#card", "#cards");
  const plot = create("#plot", "#charts");
  const graph = $("canvas", plot);
  const tip = $(".tooltip", plot);
  const view = { card, plot, graph, tip, source, index: -1 };
  if (isTotal) {
    $(".uptime dt", card).textContent = "Sources online";
    $('[data-field="bytes"]', card).previousElementSibling.textContent = "Mount totals";
  }
  graph.addEventListener("pointermove", (e) => {
    const rect = graph.getBoundingClientRect();
    const next = Math.floor((e.clientX - rect.left - view.left) / view.step);
    view.index = Math.min(view.rows.length - 1, Math.max(0, next));
    renderPlot(view);
  });
  function hide() {
    view.index = -1;
    renderPlot(view);
  }
  graph.addEventListener("pointerleave", hide);
  graph.addEventListener("blur", hide);
  graph.addEventListener("keydown", (e) => {
    if (e.key === "Escape") return hide();
    if (!["ArrowLeft", "ArrowRight"].includes(e.key)) return;
    e.preventDefault();
    const n = view.rows.length;
    view.index =
      view.index < 0
        ? n - 1
        : Math.max(0, Math.min(n - 1, view.index + (e.key === "ArrowRight" ? 1 : -1)));
    renderPlot(view);
  });
  views.set(source.id, view);
}

function canvasContext(node) {
  const w = node.clientWidth,
    h = node.clientHeight;
  const scale = window.devicePixelRatio || 1;
  if (node.width !== Math.round(w * scale) || node.height !== Math.round(h * scale)) {
    node.width = Math.round(w * scale);
    node.height = Math.round(h * scale);
  }
  const ctx = node.getContext("2d");
  ctx.setTransform(scale, 0, 0, scale, 0, 0);
  ctx.clearRect(0, 0, w, h);
  const style = getComputedStyle(node);
  const color = (name) => style.getPropertyValue("--" + name).trim();
  return { ctx, w, h, accent: color("accent"), line: color("line"), minor: color("minor") };
}

function spark(node, values) {
  const { ctx, w, h, accent } = canvasContext(node);
  const max = Math.max(1, ...values);
  const dx = w / 60;
  ctx.fillStyle = accent;
  values.forEach((value, i) => {
    if (value == null) return;
    const height = Math.max(1, ((h - 1) * value) / max);
    ctx.globalAlpha = value ? 0.86 : 0.35;
    ctx.fillRect(w - (values.length - i) * dx, h - height, Math.max(1, dx - 1), height);
  });
  ctx.globalAlpha = 1;
}

function renderCard({ card, source }) {
  const row = data.current[source.id];
  const [value, unit] = units(row.rate);
  const rate = $(".rate", card);
  const suffix = document.createElement("span");
  suffix.textContent = unit ? unit + "/s" : "";
  rate.replaceChildren(value + " ", suffix);
  const state = $(".state", card);
  const recent = data.live.slice(-60).map((p) => p[source.id].listingRate);
  const listing = recent.slice(-5).some((n) => n > 0);
  state.dataset.state = row.status !== "ok" ? "warn" : row.rate > 0 || listing ? "active" : "idle";
  state.textContent =
    row.status === "partial"
      ? "Partial"
      : row.status !== "ok"
        ? "Offline"
        : row.rate > 0 && listing
          ? "Listing + traffic"
          : row.rate > 0
            ? "Transferring"
            : listing
              ? "Listing"
              : row.rate == null
                ? "Sampling"
                : "Idle";
  $(".pace", card).textContent = number(row.listingRate);
  spark($(".spark", card), recent);
  for (const el of card.querySelectorAll("dd")) {
    const key = el.dataset.field;
    if (key === "uptime" && source.id === "combined") {
      el.textContent =
        data.sources.filter((s) => data.current[s.id].status === "ok").length +
        " / " +
        data.sources.length;
    } else {
      el.textContent =
        key === "bytes" ? volume(row.bytes) : key === "uptime" ? duration(row.uptime) : number(row[key]);
    }
    el.classList.toggle("alert", key === "errors" && row.errors > 0);
  }
}

function renderPlot(view) {
  const { plot, source, graph, tip } = view;
  const live = data.range === "live";
  const rows = live ? data.live : data.points;
  const values = rows.map((p) => (live ? p[source.id].rate : p[source.id]));
  const measured = values.filter((n) => n != null);
  const sum = measured.length ? measured.reduce((a, b) => a + b, 0) : null;
  const max = Math.max(...measured, 0);
  const summary = $(".sum", plot);
  const value = document.createElement("strong");
  value.textContent = live && measured.length ? volume(max) + "/s" : volume(sum);
  summary.replaceChildren(value, live ? "peak" : "in range");
  const totals = data.totals[source.id];
  $(".stats", plot)
    .querySelectorAll("dd")
    .forEach((el, i) => (el.textContent = volume(totals[["today", "month", "year"][i]])));
  const { ctx, w, h, accent, line, minor } = canvasContext(graph);
  const left = live ? 88 : 70,
    width = w - left - 6,
    height = h - 40,
    top = 12,
    bottom = top + height;
  const step = width / Math.max(1, rows.length);
  Object.assign(view, { rows, left, step });
  const fmt = (n) => (n == null ? "No observation" : volume(n) + (live ? "/s" : ""));
  graph.setAttribute(
    "aria-label",
    source.label +
      " " +
      data.range +
      " traffic, " +
      summary.innerText +
      ". Use left and right arrows to inspect intervals.",
  );
  ctx.font = "11px system-ui";
  ctx.textBaseline = "middle";
  ctx.textAlign = "right";
  for (let i = 0; i <= 4; i++) {
    const y = bottom - (height * i) / 4;
    ctx.fillStyle = line;
    ctx.fillRect(left, y, width, 1);
    ctx.fillStyle = minor;
    if (max > 0 || !i) ctx.fillText(fmt((max * i) / 4), left - 8, y, left - 10);
  }
  const skip = Math.max(1, Math.ceil(72 / step));
  ctx.textAlign = "center";
  const offset = Math.max(0, Math.floor(((rows.length - 1) % skip) / 2));
  for (let i = offset; i < rows.length; i += skip) {
    const x = Math.min(w - 33, Math.max(left, left + (i + 0.5) * step));
    ctx.fillText(format(rows[i].t, live ? "clock" : data.range === "24h" ? "hour" : "day"), x, h - 10);
  }
  const gap = ctx.createPattern(stripes(line), "repeat");
  values.forEach((n, i) => {
    const x = left + step * i;
    if (n == null) {
      ctx.fillStyle = gap;
      ctx.fillRect(x, top, step + 0.2, height);
    } else {
      ctx.fillStyle = accent;
      const pad = Math.min(4, step * 0.12);
      const bh = n > 0 ? Math.max(2, (height * n) / max) : 1;
      ctx.fillRect(x + pad, bottom - bh, Math.max(0.75, step - 2 * pad), bh);
    }
  });
  if (!max || !measured.length) {
    const text = !measured.length
      ? "Waiting for observations"
      : live
        ? "No traffic in the live window"
        : "No bytes transferred in this range";
    ctx.fillStyle = minor;
    ctx.fillText(text, left + width / 2, top + height * 0.4, width - 12);
  }
  const i = view.index;
  tip.hidden = i < 0 || i >= rows.length;
  if (!tip.hidden) {
    ctx.fillStyle = accent;
    ctx.globalAlpha = 0.15;
    ctx.fillRect(left + i * step, top, Math.max(2, step), height);
    ctx.globalAlpha = 1;
    tip.classList.toggle("flip", i > rows.length / 2);
    const row = rows[i];
    const lines = [
      format(row.t, data.range === "1y" ? "date" : "full"),
      source.label + "  " + fmt(values[i]),
    ];
    if (source.id === "combined" && data.sources.length <= 5) {
      for (const s of data.sources) lines.push(s.label + "  " + fmt(live ? row[s.id].rate : row[s.id]));
    }
    tip.textContent = lines.join("\n");
  }
}

function stripes(color) {
  const tile = document.createElement("canvas");
  tile.width = tile.height = 9;
  const ctx = tile.getContext("2d");
  ctx.strokeStyle = color;
  ctx.moveTo(0, 9);
  ctx.lineTo(9, 0);
  ctx.stroke();
  return tile;
}

function render() {
  if (!data) return;
  const next = JSON.stringify([data.sources, data.timezone, data.title]);
  if (next !== signature) {
    signature = next;
    views.clear();
    dates.clear();
    $("#cards").replaceChildren();
    $("#charts").replaceChildren();
    $(".host").textContent = data.title;
    document.title = data.title + " · rclonemeter";
    $("#timezone").textContent = data.timezone;
    if (data.sources.length > 1) makeSection({ id: "combined", label: "Combined" }, -1);
    data.sources.forEach(makeSection);
    $("#cards").className = "grid" + (views.size === 1 ? " one" : views.size % 3 === 0 ? "" : " two");
    $("#charts").className = "plots" + (views.size === 1 ? " one" : "");
  }
  const state = data.current.combined;
  const status = $("#status");
  status.dataset.state = state.status === "ok" ? "ok" : "warn";
  status.textContent =
    state.status === "ok" ? "Live" : state.status === "partial" ? "Partial data" : "Sources offline";
  $("#updated").textContent = "Updated " + format(state.at, "clock");
  for (const view of views.values()) {
    renderCard(view);
    renderPlot(view);
  }
  $("#coverage").textContent =
    "Monitoring began · " +
    data.sources.map((s) => s.label + " " + format(data.began[s.id], "date")).join("   ·   ") +
    "  ·  " +
    data.timezone;
}

async function refresh() {
  clearTimeout(timer);
  if (request) request.abort();
  const controller = new AbortController();
  request = controller;
  try {
    const r = await fetch("/api/dashboard?range=" + range, {
      cache: "no-store",
      signal: controller.signal,
    });
    if (!r.ok) throw Error("Dashboard unavailable");
    const result = await r.json();
    if (request !== controller) return;
    data = result;
    render();
  } catch (err) {
    if (controller.signal.aborted) return;
    $("#status").dataset.state = "warn";
    $("#status").textContent = "Connection lost · retrying";
  } finally {
    if (request === controller) timer = setTimeout(refresh, 2000);
  }
}

function select(period) {
  range = period;
  controls.forEach((btn) => btn.setAttribute("aria-pressed", String(btn.dataset.period === range)));
  $("#csv").href = "/api/history.csv?source=all&range=" + range;
  for (const view of views.values()) view.index = -1;
  refresh();
}
controls.forEach((btn) =>
  btn.addEventListener("click", () => {
    history.replaceState(null, "", "?range=" + btn.dataset.period);
    select(btn.dataset.period);
  }),
);
addEventListener("resize", render);
matchMedia("(prefers-color-scheme:dark)").addEventListener("change", render);
select(range);
