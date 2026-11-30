(function () {
  "use strict";

  const KIND_META = {
    fact: { label: "事实", color: "#5b7cfa" },
    preference: { label: "偏好", color: "#a35cff" },
    decision: { label: "决策", color: "#f59e0b" },
    task: { label: "任务", color: "#10b981" },
    event: { label: "事件", color: "#ef4444" },
    note: { label: "笔记", color: "#8b98a8" },
  };
  const KIND_ORDER = ["fact", "preference", "decision", "task", "event", "note"];
  const STATUS_ORDER = ["active", "superseded", "expired", "deleted", "candidate"];
  const PAGE_COPY = {
    runs: ["过程", "每次会话的 run 与工具步骤，只在过程页查看。"],
    overview: ["总览", "安静地查看你的 Agent 记住了什么。"],
    memories: ["记忆", "浏览并检查存储中的每一个原子。"],
    graph: ["主题分布", "按主主题查看记忆的时间分布和活跃度。"],
  };

  const state = {
    atoms: [],
    doctor: null,
    view: "overview",
    search: "",
    topic: "all",
    category: "all",
    status: "all",
    kind: "all",
    factClassFilter: "all",
    graphTopic: "all",
    graphCategory: "all",
    graphKind: "all",
    selectedId: null,
    runs: [],
    selectedRun: null,
    graphSimulation: null,
    graphChart: null,
  };

  const $ = (selector, root) => (root || document).querySelector(selector);
  const $$ = (selector, root) => Array.from((root || document).querySelectorAll(selector));

  document.addEventListener("DOMContentLoaded", init);

  function init() {
    initTheme();
    bindEvents();
    const initialView = window.location.hash.replace(/^#/, "");
    if (PAGE_COPY[initialView]) setView(initialView);
    loadData();
  }

  function bindEvents() {
    $$("[data-view]").forEach((button) => {
      button.addEventListener("click", (event) => {
        event.preventDefault();
        setView(button.dataset.view);
      });
    });

    $("#runs-detail").addEventListener("click", (event) => {
      const row = event.target.closest("[data-event-id]");
      if (!row) return;
      loadEventBody(row.dataset.eventId);
    });

    $("#runs-list").addEventListener("click", (event) => {
      const row = event.target.closest("[data-run-id]");
      if (!row) return;
      loadRunDetail(row.dataset.runId);
    });

    $("#theme-toggle").addEventListener("click", () => {
      setTheme(currentTheme() === "dark" ? "light" : "dark");
    });

    $("#global-search").addEventListener("input", (event) => {
      state.search = event.target.value.trim();
      $("#memory-search").value = state.search;
      if (state.view !== "memories") setView("memories");
      renderMemories();
    });

    $("#memory-search").addEventListener("input", (event) => {
      state.search = event.target.value.trim();
      $("#global-search").value = state.search;
      renderMemories();
    });

    $("#topic-filter").addEventListener("change", (event) => {
      state.topic = event.target.value;
      renderMemories();
    });

    $("#category-filter").addEventListener("change", (event) => {
      state.category = event.target.value;
      renderMemories();
    });

    $("#status-filter").addEventListener("change", (event) => {
      state.status = event.target.value;
      renderMemories();
    });

    $("#kind-filter").addEventListener("change", (event) => {
      state.kind = event.target.value;
      renderMemories();
    });

    document.querySelectorAll(".filter-tab").forEach((tab) => {
      tab.addEventListener("click", () => {
        document.querySelectorAll(".filter-tab").forEach((t) => t.classList.remove("is-active"));
        tab.classList.add("is-active");
        state.factClassFilter = tab.dataset.fc || "all";
        renderMemories();
      });
    });

    ["graph-show-state", "graph-show-stale", "graph-show-contradict"].forEach((id) => {
      const el = document.getElementById(id);
      if (el) el.addEventListener("change", () => renderGraph());
    });

    $("#graph-topic").addEventListener("change", (event) => {
      state.graphTopic = event.target.value;
      renderGraph();
    });

    $("#graph-category").addEventListener("change", (event) => {
      state.graphCategory = event.target.value;
      renderGraph();
    });

    $("#graph-kind").addEventListener("change", (event) => {
      state.graphKind = event.target.value;
      renderGraph();
    });

    $("#graph-reset").addEventListener("click", () => renderGraph());

    $("#memory-body").addEventListener("click", handleRowClick);
    $("#recent-body").addEventListener("click", handleRowClick);

    $("#drawer-close").addEventListener("click", closeDrawer);
    $("#drawer-overlay").addEventListener("click", closeDrawer);

    document.addEventListener("keydown", (event) => {
      if (event.key === "Escape") closeDrawer();
      if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        $("#global-search").focus();
      }
    });

    window.addEventListener("resize", () => {
      if (state.view === "graph") {
        window.clearTimeout(window.__memoryGraphResize);
        window.__memoryGraphResize = window.setTimeout(renderGraph, 160);
      }
    });
  }

  async function loadData() {
    setLoading(true);
    try {
      const [doctor, atomResponse] = await Promise.all([
        fetchJSON("/api/doctor"),
        fetchJSON("/api/atoms?include_inactive=true&limit=2000"),
      ]);
      state.doctor = doctor;
      state.atoms = Array.isArray(atomResponse.atoms) ? atomResponse.atoms : [];
      setDaemonState(true);
      renderAll();
    } catch (error) {
      setDaemonState(false);
      showToast("无法连接记忆服务。请先运行：zmem daemon start");
      renderAll();
    } finally {
      setLoading(false);
    }
  }

  function renderAll() {
    refreshCategoryOptions();
    refreshTopicOptions();
    renderOverview();
    renderMemories();
    if (state.view === "graph") renderGraph();
  }

function renderOverview() {
  const counts = state.doctor && state.doctor.counts ? state.doctor.counts : {};
  const active = numberOr(counts.active_atoms, state.atoms.filter((atom) => atom.status === "active").length);
  const total = numberOr(counts.atoms, state.atoms.length);
  const events = numberOr(counts.memory_events, 0);
  const stateAtoms = numberOr(counts.state_atoms, 0);
  const staleAtoms = numberOr(counts.stale_state_atoms, 0);
  const contradictPairs = numberOr(counts.cross_trust_contradiction_pairs, 0);
  const watchFailures = numberOr(counts.watch_failures, 0);

  $("#stat-active").textContent = formatNumber(active);
  $("#stat-total").textContent = formatNumber(total);
  $("#stat-events").textContent = formatNumber(events);
  $("#stat-active-note").textContent = active === 0 ? "还没有活跃记忆" : "当前 Agent 可见";
  $("#stat-state").textContent = formatNumber(stateAtoms);
  $("#stat-stale").textContent = formatNumber(staleAtoms);
  $("#stat-contradict").textContent = formatNumber(contradictPairs);
  $("#stat-watch").textContent = formatNumber(watchFailures);

  const healthRow = $("#v5-health-row");
  if (stateAtoms > 0) {
    healthRow.hidden = false;
    renderHealthBars();
    renderStateList();
  }

  renderCategoryBars();
  renderKindBars();
  renderStatusList();
  renderRecent();
}

  function atomFactClass(atom) {
    if (!atom) return "";
    return (atom.fact_class || "").trim();
  }

  function atomVerifiedAt(atom) {
    return atom ? (atom.verified_at || null) : null;
  }

  function atomCorroboratedBy(atom) {
    if (!atom || !atom.claim || !atom.claim.qualifiers) return "";
    return atom.claim.qualifiers.corroborated_by || "";
  }

function stateStalenessUI(atom) {
  if (atomFactClass(atom) !== "state") return null;
  const verified = atomVerifiedAt(atom) || atom.valid_from || atom.recorded_at;
  if (!verified) return { level: "unverified", label: "未证实", ratio: 0 };
  const now = Date.now();
  const age = now - new Date(verified).getTime();
  const horizon = 336 * 3600 * 1000;
  const ratio = age / horizon;
  if (ratio > 2) return { level: "stale", label: "严重陈旧", ratio };
  if (ratio > 1) return { level: "overdue", label: "超龄", ratio };
  return { level: "fresh", label: "已证实", ratio };
}

function stalenessBarClass(atom) {
  const s = stateStalenessUI(atom);
  if (!s) return "na";
  return s.level;
}

function renderHealthBars() {
  const all = state.atoms.filter((a) => a.status === "active" && a.kind === "fact");
  const stateCount = all.filter((a) => atomFactClass(a) === "state").length;
  const evergreenCount = all.filter((a) => atomFactClass(a) === "evergreen").length;
  const unclassified = all.length - stateCount - evergreenCount;
  const holder = $("#health-bars");
  if (!holder) return;
  const items = [
    { label: "State（可变状态）", count: stateCount, color: "var(--amber)" },
    { label: "常青（不变知识）", count: evergreenCount, color: "var(--green)" },
    { label: "未分类", count: unclassified, color: "var(--line-strong)" },
  ];
  holder.replaceChildren();
  items.forEach((item) => {
    const pct = all.length ? Math.round((item.count / all.length) * 100) : 0;
    const row = document.createElement("div");
    row.className = "bar-row";
    row.innerHTML = '<span class="bar-label">' + esc(item.label) + '</span>' +
      '<span class="bar-track"><span class="bar-fill" style="width:' + pct + "%;background:" + item.color + '"></span></span>' +
      '<span class="bar-value">' + item.count + " 条 (" + pct + "%)</span>";
    holder.append(row);
  });
}

function renderStateList() {
  const stateAtoms = state.atoms
    .filter((a) => a.status === "active" && atomFactClass(a) === "state")
    .sort((a, b) => new Date(atomVerifiedAt(b) || b.recorded_at) - new Date(atomVerifiedAt(a) || a.recorded_at))
    .slice(0, 10);
  const holder = $("#state-list");
  if (!holder) return;
  holder.replaceChildren();
  if (!stateAtoms.length) {
    holder.innerHTML = '<p class="empty-state" style="padding:12px">没有 State 类原子</p>';
    return;
  }
  stateAtoms.forEach((atom) => {
    const s = stateStalenessUI(atom);
    const row = document.createElement("div");
    row.className = "state-list-row";
    const meta = [];
    if (s) meta.push('<span class="verify-status ' + s.level + '">' + s.label + "</span>");
    const corroborated = atomCorroboratedBy(atom);
    if (corroborated) meta.push('<span style="color:var(--green);font-size:10px">协同: ' + esc(corroborated) + "</span>");
    row.innerHTML =
      '<span class="staleness-bar ' + (s ? s.level : "na") + '"></span>' +
      '<div class="info"><div class="text">' + esc(atom.text || "") + "</div>" +
      '<div class="meta">' + meta.join("") + "</div></div>" +
      '<span style="font-size:10px;color:var(--muted)">' + esc(relativeTime(atom.recorded_at)) + "</span>";
    row.addEventListener("click", () => openDetail(atom.id));
    holder.append(row);
  });
}

  function refreshCategoryOptions() {
    const categories = Array.from(new Set(state.atoms.map(atomCategory))).sort((a, b) => a.localeCompare(b, "zh-CN"));
    [
      ["#category-filter", state.category],
      ["#graph-category", state.graphCategory],
    ].forEach(([selector, selected]) => {
      const select = $(selector);
      if (!select) return;
      select.replaceChildren(new Option("全部分类", "all"));
      categories.forEach((category) => select.append(new Option(category, category)));
      select.value = categories.includes(selected) ? selected : "all";
      if (selected !== "all" && !categories.includes(selected)) {
        if (selector === "#category-filter") state.category = "all";
        else state.graphCategory = "all";
      }
    });
  }

  function refreshTopicOptions() {
    const counts = new Map();
    state.atoms.forEach((atom) => {
      atomTopics(atom).forEach((topic) => counts.set(topic, (counts.get(topic) || 0) + 1));
    });
    const topics = Array.from(counts.entries())
      .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0], "zh-CN"))
      .map(([topic]) => topic);
    [
      ["#topic-filter", state.topic, "全部主题"],
      ["#graph-topic", state.graphTopic, "全部主题"],
    ].forEach(([selector, selected, allLabel]) => {
      const select = $(selector);
      if (!select) return;
      select.replaceChildren(new Option(allLabel, "all"));
      topics.forEach((topic) => select.append(new Option(topic, topic)));
      select.value = topics.includes(selected) ? selected : "all";
      if (selected !== "all" && !topics.includes(selected)) {
        if (selector === "#topic-filter") state.topic = "all";
        else state.graphTopic = "all";
      }
    });
  }

  function renderCategoryBars() {
    const counts = new Map();
    state.atoms.forEach((atom) => {
      const category = atomTopic(atom);
      counts.set(category, (counts.get(category) || 0) + 1);
    });
    const rows = Array.from(counts.entries()).sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0], "zh-CN"));
    const max = Math.max(1, ...counts.values());
    const container = $("#category-bars");
    container.replaceChildren();
    if (!rows.length) {
      container.innerHTML = '<div class="empty-state">还没有主题分类。</div>';
      return;
    }
    rows.slice(0, 10).forEach(([category, count]) => {
      const row = document.createElement("div");
      row.className = "category-row";
      row.innerHTML =
        '<span class="category-name" title="' + esc(category) + '">' + esc(category) + "</span>" +
        '<div class="category-track"><div class="category-fill" style="width:' + Math.max(count ? 4 : 0, (count / max) * 100) + '%"></div></div>' +
        '<span class="category-count">' + count + "</span>";
      container.appendChild(row);
    });
  }

  function renderKindBars() {
    const counts = new Map(KIND_ORDER.map((kind) => [kind, 0]));
    state.atoms.forEach((atom) => {
      const kind = KIND_META[atom.kind] ? atom.kind : "note";
      counts.set(kind, (counts.get(kind) || 0) + 1);
    });
    const max = Math.max(1, ...counts.values());
    const container = $("#kind-bars");
    container.replaceChildren();

    KIND_ORDER.forEach((kind) => {
      const count = counts.get(kind) || 0;
      const row = document.createElement("div");
      row.className = "bar-row";
      row.innerHTML =
        '<span class="bar-label">' + esc(KIND_META[kind].label) + "</span>" +
        '<div class="bar-track"><div class="bar-fill" style="width:' + Math.max(count ? 4 : 0, (count / max) * 100) + "%;background:" + KIND_META[kind].color + '"></div></div>' +
        '<span class="bar-count">' + count + "</span>";
      container.appendChild(row);
    });
  }

  function renderStatusList() {
    const counts = new Map(STATUS_ORDER.map((status) => [status, 0]));
    state.atoms.forEach((atom) => counts.set(atom.status, (counts.get(atom.status) || 0) + 1));
    const container = $("#status-list");
    container.replaceChildren();

    STATUS_ORDER.forEach((status) => {
      const row = document.createElement("div");
      row.className = "status-row";
      row.innerHTML =
        '<span class="status-name"><i class="status-dot-sm ' + statusClass(status) + '"></i>' + esc(statusLabel(status)) + "</span>" +
        '<span class="status-count">' + (counts.get(status) || 0) + "</span>";
      container.appendChild(row);
    });
  }

  function renderRecent() {
    const atoms = state.atoms
      .slice()
      .sort((a, b) => new Date(b.recorded_at).getTime() - new Date(a.recorded_at).getTime())
      .slice(0, 6);
    const body = $("#recent-body");
    body.replaceChildren();
    setEmpty($("#recent-empty"), atoms.length === 0);

    atoms.forEach((atom) => {
      const tr = document.createElement("tr");
      tr.dataset.id = atom.id;
      tr.innerHTML =
        "<td>" + memoryCell(atom) + "</td>" +
        '<td><span class="badge ' + kindClass(atom.kind) + '">' + esc(kindLabel(atom.kind)) + "</span></td>" +
        '<td><span class="badge ' + statusClass(atom.status) + '">' + esc(statusLabel(atom.status)) + "</span></td>" +
        '<td><span class="memory-date">' + esc(relativeTime(atom.recorded_at)) + "</span></td>";
      body.appendChild(tr);
    });
  }

  function renderMemories() {
    const filtered = filteredAtoms();
    $("#memory-count").textContent = filtered.length + " 条记忆";
    const body = $("#memory-body");
    body.replaceChildren();
    setEmpty($("#memory-empty"), filtered.length === 0);
    updateFilterTabCounts();

    filtered.forEach((atom) => {
      const tr = document.createElement("tr");
      tr.dataset.id = atom.id;
      const fc = atomFactClass(atom);
      const staleness = stalenessBarClass(atom);
      const s = stateStalenessUI(atom);
      const corroborated = atomCorroboratedBy(atom);
      const fcBadge = fc === "state"
        ? '<span class="fact-class-badge state">State</span>'
        : fc === "evergreen"
          ? '<span class="fact-class-badge evergreen">常青</span>'
          : '<span class="fact-class-badge none">—</span>';
      const trustBadge = '<span class="trust-badge ' + esc(atom.trust || "user") + '">' + esc(atom.trust || "user") + "</span>";
      let verifyCell = '<span style="color:var(--muted);font-size:11px">—</span>';
      if (s) {
        verifyCell = '<span class="verify-status ' + s.level + '">' + s.label + "</span>";
        if (corroborated) verifyCell += ' <span style="color:var(--green);font-size:9px">✓协同</span>';
      }
      tr.innerHTML =
        '<td><span class="staleness-bar ' + staleness + '"></span></td>' +
        "<td>" + memoryCell(atom) + "</td>" +
        "<td>" + fcBadge + "</td>" +
        '<td><span class="badge ' + kindClass(atom.kind) + '">' + esc(kindLabel(atom.kind)) + "</span></td>" +
        '<td><span class="badge ' + statusClass(atom.status) + '">' + esc(statusLabel(atom.status)) + "</span></td>" +
        "<td>" + trustBadge + "</td>" +
        "<td>" + verifyCell + "</td>" +
        '<td><span class="confidence">' + formatConfidence(atom.confidence) + "</span></td>" +
        '<td><span class="memory-date">' + esc(relativeTime(atom.recorded_at)) + "</span></td>";
      body.appendChild(tr);
    });
  }

  function updateFilterTabCounts() {
    const active = state.atoms.filter((a) => a.status === "active");
    const all = active.length;
    const stateCount = active.filter((a) => atomFactClass(a) === "state").length;
    const evergreenCount = active.filter((a) => atomFactClass(a) === "evergreen").length;
    const unclassified = all - stateCount - evergreenCount;
    const set = (id, v) => { const el = $(id); if (el) el.textContent = v; };
    set("#fc-all", all);
    set("#fc-state", stateCount);
    set("#fc-evergreen", evergreenCount);
    set("#fc-unclassified", unclassified);
  }

  function filteredAtoms() {
    const query = state.search.toLowerCase();
    const fcFilter = state.factClassFilter || "all";
    return state.atoms
      .filter((atom) => state.topic === "all" || atomTopics(atom).includes(state.topic))
      .filter((atom) => state.category === "all" || atomCategory(atom) === state.category)
      .filter((atom) => state.status === "all" || atom.status === state.status)
      .filter((atom) => state.kind === "all" || atom.kind === state.kind)
      .filter((atom) => {
        if (fcFilter === "all") return true;
        const fc = atomFactClass(atom);
        if (fcFilter === "state") return fc === "state";
        if (fcFilter === "evergreen") return fc === "evergreen";
        if (fcFilter === "unclassified") return fc !== "state" && fc !== "evergreen";
        return true;
      })
      .filter((atom) => {
        if (!query) return true;
        const subject = atom.claim && atom.claim.subject ? atom.claim.subject.name || atom.claim.subject.id : "";
        const object = atom.claim && atom.claim.object ? atom.claim.object.literal || (atom.claim.object.entity && atom.claim.object.entity.name) || "" : "";
        return [atom.text, atom.kind, atom.status, subject, object, atom.claim && atom.claim.predicate, ...atomTopics(atom)]
          .filter(Boolean)
          .some((value) => String(value).toLowerCase().includes(query));
      })
      .sort((a, b) => new Date(b.recorded_at).getTime() - new Date(a.recorded_at).getTime());
  }

  function renderVerifyBlock(atom) {
    const holder = $("#drawer-verify");
    if (!holder) return;
    holder.replaceChildren();
    const fc = atomFactClass(atom);
    if (fc !== "state") {
      if (fc === "evergreen") {
        holder.innerHTML = '<div style="display:flex;align-items:center;gap:10px;padding:8px 0"><span class="fact-class-badge evergreen">常青</span><span style="font-size:12px;color:var(--muted)">不变的领域知识，无验证需求</span></div>';
      } else {
        holder.innerHTML = '<div style="display:flex;align-items:center;gap:10px;padding:8px 0"><span class="fact-class-badge none">未分类</span><span style="font-size:12px;color:var(--muted)">运行 zmem classify --apply 进行分类</span></div>';
      }
      return;
    }
    const s = stateStalenessUI(atom);
    const verified = atomVerifiedAt(atom);
    const corroborated = atomCorroboratedBy(atom);
    const ratioPct = s ? Math.round(s.ratio * 100) : 0;
    let gaugeContent = "";
    if (s && verified) {
      gaugeContent = '<div class="verify-gauge ' + s.level + '"><div class="inner">' + ratioPct + "%</div></div>";
    } else {
      gaugeContent = '<div class="verify-gauge none"><div class="inner">—</div></div>';
    }
    const label = s ? s.label : "未证实";
    const detailText = verified
      ? "验证于 " + relativeTime(verified) + " · horizon 14 天 · staleness " + ratioPct + "%"
      : "从未验证 · 以记录时间起算";
    let html = '<div class="verify-block">' + gaugeContent +
      '<div class="verify-info"><span class="label ' + (s ? s.level : "none") + '">' + label + "</span>" +
      '<span class="detail">' + detailText + "</span></div></div>";
    if (corroborated) {
      html += '<div style="margin-top:6px"><span class="corroborated-tag">✓ 协同验证</span> <span style="font-size:11px;color:var(--muted)">来源: ' + esc(corroborated) + "</span></div>";
    }
    holder.innerHTML = html;
  }

  function memoryCell(atom) {
    const subject = atom.claim && atom.claim.subject ? atom.claim.subject.name || atom.claim.subject.id : "";
    const predicate = atom.claim ? atom.claim.predicate : "";
    const parts = [];
    [...atomTopics(atom).slice(0, 2), subject, predicate].forEach((value) => {
      if (value && !parts.includes(value)) parts.push(value);
    });
    const sub = parts.join(" · ") || atom.id.slice(0, 12);
    return (
      '<span class="memory-text" title="' + esc(atom.text) + '">' + esc(atom.text) + "</span>" +
      '<span class="memory-sub">' + esc(sub) + "</span>"
    );
  }

  function handleRowClick(event) {
    const row = event.target.closest("tr[data-id]");
    if (row) openDetail(row.dataset.id);
  }

  function renderGraphLegacy() {
    const holder = $("#graph-container");
    const empty = $("#graph-empty");
    if (state.graphSimulation) {
      state.graphSimulation.stop();
      state.graphSimulation = null;
    }
    holder.querySelectorAll("svg").forEach((svg) => svg.remove());

    const atoms = state.atoms
      .filter(isGraphVisible)
      .filter((atom) => state.graphCategory === "all" || atomCategory(atom) === state.graphCategory)
      .filter((atom) => state.graphKind === "all" || atom.kind === state.graphKind)
      .sort((a, b) => memoryActivity(b).score - memoryActivity(a).score)
      .slice(0, 300);
    $("#graph-count").textContent = atoms.length + " 个活跃记忆";

    if (!atoms.length) {
      setEmpty(empty, true);
      return;
    }
    setEmpty(empty, false);

    if (typeof d3 === "undefined") {
      showToast("关系图组件未加载。");
      return;
    }

    const width = Math.max(320, holder.clientWidth);
    const height = Math.max(320, holder.clientHeight);
    const groups = new Map();
    atoms.forEach((atom) => {
      const subject = atom.claim && atom.claim.subject ? atom.claim.subject : null;
      const key = subject ? subject.id || (subject.name || "").toLowerCase() : "";
      if (!key) return;
      if (!groups.has(key)) groups.set(key, []);
      groups.get(key).push(atom);
    });

    const nodes = atoms.map((atom) => ({
      id: atom.id,
      text: atom.text || atom.id,
      kind: atom.kind || "note",
      status: atom.status || "active",
      importance: Number(atom.importance) || 0.5,
      visibility: atom.visibility || "namespace",
      activity: memoryActivity(atom),
      atom,
    }));
    const links = [];
    groups.forEach((members) => {
      if (members.length < 2) return;
      const hub = members[0].id;
      members.slice(1).forEach((member) => {
        links.push({ source: hub, target: member.id, type: "共享主题", weight: 1 });
      });
    });

    const svg = d3
      .select(holder)
      .append("svg")
      .attr("viewBox", [0, 0, width, height])
      .attr("role", "img")
      .attr("aria-label", "记忆关系图");

    const root = svg.append("g");
    const zoom = d3
      .zoom()
      .scaleExtent([0.3, 3])
      .on("zoom", (event) => root.attr("transform", event.transform));
    svg.call(zoom);
    svg.on("dblclick.zoom", null);

    const showContradict = $("#graph-show-contradict") && $("#graph-show-contradict").checked;
    const link = root
      .append("g")
      .selectAll("line")
      .data(links)
      .join("line")
      .attr("class", "link")
      .attr("stroke-width", (datum) => (datum.contradiction ? 2 : 1.1))
      .attr("stroke", (datum) => (datum.contradiction ? getCssVar("--red") : getCssVar("--line-strong")))
      .attr("stroke-dasharray", (datum) => (datum.contradiction ? "6,4" : "none"))
      .attr("stroke-opacity", (datum) => (datum.contradiction ? 0.8 : 0.4));

    const node = root
      .append("g")
      .selectAll("g")
      .data(nodes)
      .join("g")
      .attr("class", "node")
      .style("cursor", "pointer")
      .on("click", (event, datum) => {
        event.stopPropagation();
        openDetail(datum.id);
      });

    const radius = (datum) => 5 + Math.sqrt(Math.min(1, Math.max(0, datum.activity.score) / 2.4)) * 16;
    const showState = $("#graph-show-state") && $("#graph-show-state").checked;
    const showStale = $("#graph-show-stale") && $("#graph-show-stale").checked;

    node
      .append("circle")
      .attr("r", radius)
      .attr("fill", (datum) => (KIND_META[datum.kind] ? KIND_META[datum.kind].color : KIND_META.note.color))
      .attr("fill-opacity", (datum) => {
        let opacity = Math.min(1, 0.55 + datum.activity.score * 0.35);
        const s = stateStalenessUI(datum.atom);
        if (showStale && s && (s.level === "overdue" || s.level === "stale")) opacity = 0.25;
        return opacity;
      })
      .attr("stroke", (datum) => {
        const fc = atomFactClass(datum.atom);
        if (showState && fc === "state") return getCssVar("--amber");
        return datum.visibility === "global" ? getCssVar("--accent") : getCssVar("--surface");
      })
      .attr("stroke-width", (datum) => {
        const fc = atomFactClass(datum.atom);
        if (showState && fc === "state") return 3;
        return datum.visibility === "global" ? 2.5 : 2;
      })
      .append("title")
      .text((datum) => {
        const fc = atomFactClass(datum.atom);
        const s = stateStalenessUI(datum.atom);
        let tip = datum.text + " · 活跃度 " + formatConfidence(Math.min(1, datum.activity.score));
        if (fc === "state") tip += " · State";
        if (fc === "evergreen") tip += " · 常青";
        if (s) tip += " · " + s.label;
        return tip;
      });

    if (nodes.length <= 80) {
      node
        .append("text")
        .attr("dy", (datum) => radius(datum) + 13)
        .text((datum) => truncate(datum.text, 28));
    }

    const simulation = d3
      .forceSimulation(nodes)
      .force(
        "link",
        d3
          .forceLink(links)
          .id((datum) => datum.id)
          .distance(105)
          .strength(0.32)
      )
      .force("charge", d3.forceManyBody().strength(-190))
      .force("center", d3.forceCenter(width / 2, height / 2))
      .force(
        "collide",
        d3.forceCollide().radius((datum) => radius(datum) + 14)
      )
      .on("tick", () => {
        link
          .attr("x1", (datum) => datum.source.x)
          .attr("y1", (datum) => datum.source.y)
          .attr("x2", (datum) => datum.target.x)
          .attr("y2", (datum) => datum.target.y);
        node.attr("transform", (datum) => "translate(" + datum.x + "," + datum.y + ")");
      });

    node.call(
      d3
        .drag()
        .on("start", (event, datum) => {
          if (!event.active) simulation.alphaTarget(0.25).restart();
          datum.fx = datum.x;
          datum.fy = datum.y;
        })
        .on("drag", (event, datum) => {
          datum.fx = event.x;
          datum.fy = event.y;
        })
        .on("end", (event, datum) => {
          if (!event.active) simulation.alphaTarget(0);
          datum.fx = null;
          datum.fy = null;
        })
    );

    state.graphSimulation = simulation;
  }

  async function openDetail(id) {
    state.selectedId = id;
    openDrawer();
    $("#drawer-title").textContent = "正在加载记忆…";
    $("#drawer-text").textContent = "";
    $("#drawer-claim").replaceChildren();
    $("#drawer-evidence").textContent = "";
    $("#drawer-source").textContent = "";
    $("#drawer-meta").replaceChildren();
    $("#drawer-history").replaceChildren();
    $("#drawer-verify").replaceChildren();

    try {
      const [detail, history] = await Promise.all([
        fetchJSON("/api/atoms/" + encodeURIComponent(id)),
        fetchJSON("/api/events?atom_id=" + encodeURIComponent(id) + "&limit=50"),
      ]);
      const atom = detail.atom;
      renderDetail(atom, history.events || []);
    } catch (error) {
      $("#drawer-title").textContent = "无法读取记忆";
      $("#drawer-text").textContent = error.message || "无法加载这条记忆。";
    }
  }

  function renderDetail(atom, events) {
    const kind = atom.kind || "note";
    const status = atom.status || "active";
    $("#drawer-kind").textContent = kindLabel(kind);
    $("#drawer-kind").className = "badge " + kindClass(kind);
    $("#drawer-status").textContent = statusLabel(status);
    $("#drawer-status").className = "badge " + statusClass(status);
    $("#drawer-title").textContent = atom.text || "未命名记忆";
    $("#drawer-text").textContent = atom.claim && atom.claim.predicate ? "声明：" + (atom.claim.subject && atom.claim.subject.name ? atom.claim.subject.name : "主题") + " · " + atom.claim.predicate : "";

    renderVerifyBlock(atom);

    const claimRows = [
      ["主题", entityLabel(atom.claim && atom.claim.subject)],
      ["谓词", atom.claim && atom.claim.predicate],
      ["客体", objectLabel(atom.claim && atom.claim.object)],
      ["极性", atom.claim && atom.claim.polarity],
    ];
    const claim = $("#drawer-claim");
    claimRows.forEach(([key, value]) => {
      if (!value) return;
      const keyCell = document.createElement("span");
      keyCell.className = "claim-key";
      keyCell.textContent = key;
      const valueCell = document.createElement("span");
      valueCell.className = "claim-value";
      valueCell.textContent = value;
      claim.append(keyCell, valueCell);
    });
    if (!claim.children.length) {
      const empty = document.createElement("span");
      empty.className = "claim-value";
      empty.textContent = "没有记录结构化声明。";
      claim.append(empty);
    }

    const evidence = atom.evidence || {};
    $("#drawer-evidence").textContent = evidence.span || "没有记录证据片段。";
    const sourceBits = [];
    if (evidence.source_event_id) sourceBits.push("来源事件：" + evidence.source_event_id);
    if (evidence.start || evidence.end) sourceBits.push("偏移：" + (evidence.start || 0) + "–" + (evidence.end || 0));
    $("#drawer-source").textContent = sourceBits.join("  ·  ");

    const meta = [
      ["ID", atom.id],
      ["版本", "v" + (atom.version || 1) + " / 根 " + shortId(atom.root_id)],
      ["信任级别", trustLabel(atom.trust)],
      ["可见性", visibilityLabel(atom.visibility)],
      ["置信度", formatConfidence(atom.confidence)],
      ["重要性", formatConfidence(atom.importance)],
      ["活跃度", formatConfidence(Math.min(1, memoryActivity(atom).score))],
      ["衰减", formatConfidence(memoryActivity(atom).decay)],
      ["记录时间", formatDate(atom.recorded_at)],
      ["过期时间", atom.expires_at ? formatDate(atom.expires_at) : "—"],
      ["所有者", atom.owner_agent || "—"],
      ["内容哈希", shortId(atom.content_hash)],
    ];
    const metaGrid = $("#drawer-meta");
    meta.forEach(([key, value]) => {
      if (!value) return;
      const cell = document.createElement("div");
      cell.className = "meta-cell";
      const label = document.createElement("span");
      label.className = "meta-label";
      label.textContent = key;
      const val = document.createElement("span");
      val.className = "meta-value";
      val.textContent = value;
      cell.append(label, val);
      metaGrid.appendChild(cell);
    });

    const timeline = $("#drawer-history");
    if (!events.length) {
      const empty = document.createElement("p");
      empty.className = "timeline-empty";
      empty.textContent = "暂无生命周期事件。";
      timeline.appendChild(empty);
      return;
    }
    events
      .slice()
      .sort((a, b) => (b.seq || 0) - (a.seq || 0))
      .forEach((event) => {
        const item = document.createElement("div");
        item.className = "timeline-item";
        item.innerHTML =
          '<span class="timeline-dot"></span>' +
          '<div class="timeline-body"><div class="timeline-title"><span>' +
          esc(eventLabel(event.type)) +
          '</span><span class="timeline-time">' +
          esc(relativeTime(event.recorded_at)) +
          "</span></div>" +
          '<p class="timeline-data">' +
          esc(event.actor_agent ? "操作者：" + event.actor_agent : "") +
          (event.data && Object.keys(event.data).length ? " · " + esc(JSON.stringify(event.data)) : "") +
          "</p></div>";
        timeline.appendChild(item);
      });
  }

  function openDrawer() {
    $("#drawer-overlay").hidden = false;
    $("#detail-drawer").classList.add("is-open");
    $("#detail-drawer").setAttribute("aria-hidden", "false");
    document.body.style.overflow = "hidden";
  }

  function closeDrawer() {
    $("#detail-drawer").classList.remove("is-open");
    $("#detail-drawer").setAttribute("aria-hidden", "true");
    $("#drawer-overlay").hidden = true;
    document.body.style.overflow = "";
  }

  function setView(view) {
    if (!PAGE_COPY[view]) return;
    state.view = view;
    $$(".view").forEach((section) => section.classList.toggle("is-active", section.id === "view-" + view));
    $$(".nav-item").forEach((item) => item.classList.toggle("is-active", item.dataset.view === view));
    $("#page-title").textContent = PAGE_COPY[view][0];
    $("#page-subtitle").textContent = PAGE_COPY[view][1];
    if (view === "runs") {
      loadRuns();
    }
    if (view === "graph") {
      window.requestAnimationFrame(renderGraph);
    }
  }

  const RUN_STATUS_LABELS = {
    open: "进行中",
    done: "已完成",
    failed: "失败",
    abandoned: "已放弃",
  };

  function runEscape(value) {
    return String(value == null ? "" : value)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;");
  }

  async function loadRuns() {
    setLoading(true);
    try {
      const response = await fetch("/api/runs?limit=50");
      if (!response.ok) throw new Error("runs " + response.status);
      const payload = await response.json();
      state.runs = Array.isArray(payload.runs) ? payload.runs : [];
      const keep = state.runs.some(function (run) { return run.id === state.selectedRun; });
      renderRuns();
      if (state.runs.length > 0) {
        await loadRunDetail(keep ? state.selectedRun : state.runs[0].id);
      }
    } catch (error) {
      $("#runs-list").innerHTML =
        '<p class="empty-state">无法加载过程数据：' + runEscape(error.message || error) + "</p>";
    } finally {
      setLoading(false);
    }
  }

  function renderRuns() {
    const list = $("#runs-list");
    if (!list) return;
    if (!state.runs.length) {
      list.innerHTML =
        '<p class="empty-state">还没有记录到 run。重启 OpenCode 后发一句话或执行一次工具即可。</p>';
      return;
    }
    list.innerHTML = state.runs
      .map(function (run) {
        const status = RUN_STATUS_LABELS[run.status] || run.status;
        const closed = run.closed_by ? " · " + run.closed_by : "";
        const vcs = run.vcs_ref ? run.vcs_ref : "";
        const active = run.id === state.selectedRun ? " is-active" : "";
        return (
          '<button class="run-row' + active + '" data-run-id="' + run.id + '">' +
          '<span class="run-status">' + runEscape(status + closed) + "</span>" +
          '<span class="run-goal">' + runEscape(run.goal || "(empty)") + "</span>" +
          '<span class="run-meta">' + runEscape(vcs) + "</span>" +
          "</button>"
        );
      })
      .join("");
  }

  async function loadRunDetail(id) {
    if (!id) return;
    state.selectedRun = id;
    renderRuns();
    const detail = $("#runs-detail");
    detail.innerHTML = '<p class="empty-state">加载中…</p>';
    try {
      const response = await fetch("/api/runs/" + encodeURIComponent(id));
      if (!response.ok) throw new Error("run " + response.status);
      const payload = await response.json();
      renderRunDetail(payload);
    } catch (error) {
      detail.innerHTML =
        '<p class="empty-state">加载失败：' + runEscape(error.message || error) + "</p>";
    }
  }

  function renderRunDetail(payload) {
    const detail = $("#runs-detail");
    const run = payload.run || {};
    const steps = Array.isArray(payload.steps) ? payload.steps : [];
    const rows = steps
      .map(function (step) {
        const tool = step.tool ? " · " + step.tool : "";
        return (
          '<li class="step-row' + (step.event_id ? " is-clickable" : "") + '"' +
          (step.event_id ? ' data-event-id="' + step.event_id + '"' : "") + ">" +
          '<span class="step-seq">#' + step.seq + "</span>" +
          '<span class="step-kind">' + runEscape(step.kind + tool) + "</span>" +
          '<span class="step-status step-' + runEscape(step.status) + '">' +
          runEscape(step.status) + "</span>" +
          '<span class="step-summary">' + runEscape(step.summary) + "</span>" +
          "</li>"
        );
      })
      .join("");
    detail.innerHTML =
      '<header class="run-header"><code>' + runEscape(run.id) + "</code></header>" +
      '<p class="run-detail-goal">' + runEscape(run.goal || "(empty)") + "</p>" +
      '<p class="run-detail-meta">status ' + runEscape(run.status || "-") +
      " · closed_by " + runEscape(run.closed_by || "-") +
      " · " + runEscape(run.vcs_ref || "-") + "</p>" +
      (steps.length
        ? '<ol class="step-list">' + rows + "</ol>"
        : '<p class="empty-state">这个 run 还没有步骤。</p>') +
      '<div id="run-body" class="run-body"></div>';
  }

  async function loadEventBody(id) {
    const target = $("#run-body");
    if (!target) return;
    target.innerHTML = '<p class="empty-state">加载正文…</p>';
    try {
      const response = await fetch("/api/events/" + encodeURIComponent(id));
      if (!response.ok) throw new Error("event " + response.status);
      const payload = await response.json();
      const event = payload.event || {};
      const flags = [];
      if (event.body_truncated) flags.push("已截断，原始 " + event.body_bytes + " 字节");
      if (event.legacy_body) flags.push("旧格式：正文来自事件内容");
      if (event.body_expired) flags.push("正文已过期清理");
      const head =
        '<div class="run-body-head"><code>' + runEscape(event.id || id) + "</code>" +
        (flags.length ? ' <span class="run-body-flags">' + runEscape(flags.join(" · ")) + "</span>" : "") +
        "</div>";
      const body = typeof event.body === "string" ? event.body : "";
      target.innerHTML =
        head +
        (body
          ? '<pre class="run-body-pre">' + runEscape(body) + "</pre>"
          : '<p class="empty-state">这条事件没有保存正文。</p>');
    } catch (error) {
      target.innerHTML =
        '<p class="empty-state">正文加载失败：' + runEscape(error.message || error) + "</p>";
    }
  }

  function setDaemonState(online) {
    const stateEl = $("#daemon-state");
    stateEl.classList.toggle("is-online", online);
    stateEl.classList.toggle("is-offline", !online);
    $("#daemon-label").textContent = online ? "服务在线" : "服务离线";
  }

  function setLoading(loading) {
    $("#loading").hidden = !loading;
  }

  function setEmpty(element, visible) {
    if (!element) return;
    element.hidden = !visible;
    element.style.display = visible ? "" : "none";
  }

  function showToast(message) {
    const toast = $("#toast");
    toast.textContent = message;
    toast.hidden = false;
    window.clearTimeout(showToast.timer);
    showToast.timer = window.setTimeout(() => {
      toast.hidden = true;
    }, 4200);
  }

  async function fetchJSON(path) {
    const response = await fetch(path, {
      headers: { Accept: "application/json" },
      cache: "no-store",
    });
    let body = null;
    try {
      body = await response.json();
    } catch {
      body = null;
    }
    if (!response.ok) {
      const message = body && (body.message || body.error) ? body.message || body.error : "请求失败（" + response.status + ")";
      throw new Error(message);
    }
    return body;
  }

  const CATEGORY_COLORS = [
    "#356df3", "#7a5af8", "#b45309", "#0f766e", "#b91c1c",
    "#a16207", "#0e7490", "#7e22ce", "#4d7c0f", "#475569",
  ];

  function categoryColor(name) {
    let hash = 0;
    for (let i = 0; i < name.length; i++) hash = (hash * 31 + name.charCodeAt(i)) | 0;
    return CATEGORY_COLORS[Math.abs(hash) % CATEGORY_COLORS.length];
  }

  function layoutCluster(atoms, centerRadius) {
    const placed = [];
    const sorted = atoms.slice().sort((a, b) => memoryActivity(b).score - memoryActivity(a).score);
    let ring = 0;
    while (placed.length < sorted.length && ring < 14) {
      const distance = centerRadius + 9 + ring * 18;
      const slots = Math.max(8, Math.floor((2 * Math.PI * distance) / 17));
      for (let slot = 0; slot < slots && placed.length < sorted.length; slot++) {
        const atom = sorted[placed.length];
        const radius = 4 + Math.sqrt(Math.min(1, memoryActivity(atom).score / 2.4)) * 7;
        const angle = (slot / slots) * 2 * Math.PI + ring * 0.35;
        const x = Math.cos(angle) * distance;
        const y = Math.sin(angle) * distance;
        if (Math.hypot(x, y) < centerRadius + radius + 2) continue;
        if (placed.some((p) => Math.hypot(x - p.x, y - p.y) < radius + p.radius + 1.5)) continue;
        placed.push({ x, y, radius, atom });
      }
      ring++;
    }
    const radius = placed.reduce((max, p) => Math.max(max, Math.hypot(p.x, p.y) + p.radius), centerRadius) + 8;
    return { nodes: placed, radius };
  }

  function renderBubbleGraph() {
    const holder = $("#graph-container");
    const empty = $("#graph-empty");
    if (!holder) return;
    holder.querySelectorAll("svg").forEach((svg) => svg.remove());

    const atoms = state.atoms
      .filter(isGraphVisible)
      .filter((atom) => state.graphCategory === "all" || atomCategory(atom) === state.graphCategory)
      .filter((atom) => state.graphKind === "all" || atom.kind === state.graphKind);

    if (!atoms.length) {
      $("#graph-count").textContent = "0 \u4e2a\u4e3b\u9898";
      setEmpty(empty, true);
      return;
    }

    const grouped = new Map();
    atoms.forEach((atom) => {
      const category = atomCategory(atom);
      if (!grouped.has(category)) grouped.set(category, []);
      grouped.get(category).push(atom);
    });
    const groups = Array.from(grouped.entries())
      .map(([name, members]) => {
        const centerRadius = 26 + Math.min(14, Math.sqrt(members.length) * 2.4);
        const averageActivity = members.reduce((sum, atom) => sum + memoryActivity(atom).score, 0) / members.length;
        return {
          name,
          members,
          centerRadius,
          averageActivity,
          color: categoryColor(name),
          layout: layoutCluster(members, centerRadius),
        };
      })
      .sort((a, b) => b.members.length - a.members.length || a.name.localeCompare(b.name, "zh-CN"));

    $("#graph-count").textContent = groups.length + " \u4e2a\u4e3b\u9898 \u00b7 " + atoms.length + " \u4e2a\u6d3b\u8dc3\u8bb0\u5fc6";
    setEmpty(empty, false);

    const width = Math.max(320, holder.clientWidth);
    const height = Math.max(320, holder.clientHeight);
    const maxRadius = Math.max(...groups.map((group) => group.layout.radius));
    const gap = 10;
    let columns = Math.min(5, Math.max(2, Math.floor(width / (2 * maxRadius + gap))));
    columns = Math.min(columns, groups.length);
    const rows = Math.ceil(groups.length / columns);
    const totalWidth = columns * (2 * maxRadius + gap) - gap;
    const totalHeight = rows * (2 * maxRadius + gap) - gap;
    const scale = Math.min(1, (width - 24) / Math.max(1, totalWidth), (height - 24) / Math.max(1, totalHeight));
    const offsetX = (width - totalWidth * scale) / 2;
    const offsetY = (height - totalHeight * scale) / 2;
    const cell = 2 * maxRadius + gap;

    const svg = d3
      .select(holder)
      .append("svg")
      .attr("viewBox", [0, 0, width, height])
      .attr("role", "img")
      .attr("aria-label", "按分类聚合的记忆气泡图");
    const root = svg.append("g").attr("transform", "translate(" + offsetX + "," + offsetY + ") scale(" + scale + ")");

    groups.forEach((group, index) => {
      const column = index % columns;
      const row = Math.floor(index / columns);
      const cluster = root.append("g").attr("transform", "translate(" + (column * cell + maxRadius) + "," + (row * cell + maxRadius) + ")");

      const core = cluster
        .append("g")
        .attr("class", "cluster-core")
        .style("cursor", "pointer")
        .on("click", (event) => {
          event.stopPropagation();
          state.graphCategory = group.name;
          const select = $("#graph-category");
          if (select) select.value = group.name;
          renderGraph();
        });
      core
        .append("circle")
        .attr("r", group.centerRadius)
        .attr("fill", group.color)
        .attr("stroke", getCssVar("--surface"))
        .attr("stroke-width", 3);
      core.append("title").text(group.name + " · " + group.members.length + " 条活跃记忆");
      const label = core
        .append("text")
        .attr("class", "cluster-title")
        .attr("text-anchor", "middle");
      label.append("tspan").attr("x", 0).attr("dy", "-0.2em").text(truncate(group.name, 5));
      label.append("tspan").attr("x", 0).attr("dy", "1.35em").text(group.members.length + " 条 · " + activityLabel(group.averageActivity));

      group.layout.nodes.forEach((node) => {
        const atom = node.atom;
        const bubble = cluster
          .append("g")
          .attr("class", "bubble")
          .attr("transform", "translate(" + node.x + "," + node.y + ")")
          .style("cursor", "pointer")
          .on("click", (event) => {
            event.stopPropagation();
            openDetail(atom.id);
          });
        bubble
          .append("circle")
          .attr("r", node.radius)
          .attr("fill", KIND_META[atom.kind] ? KIND_META[atom.kind].color : KIND_META.note.color)
          .attr("fill-opacity", Math.min(1, 0.55 + memoryActivity(atom).score * 0.35))
          .attr("stroke", atom.visibility === "global" ? getCssVar("--accent") : getCssVar("--surface"))
          .attr("stroke-width", atom.visibility === "global" ? 2.5 : 1.8);
        bubble
          .append("title")
          .text(atom.text + " · 活跃度 " + formatConfidence(Math.min(1, memoryActivity(atom).score)));
      });
    });
  }

  function renderGraph() {
    const holder = $("#graph-container");
    const empty = $("#graph-empty");
    if (!holder) return;

    if (state.graphChart) {
      state.graphChart.dispose();
      state.graphChart = null;
    }
    holder.querySelectorAll("canvas").forEach((canvas) => canvas.remove());

    const atoms = state.atoms
      .filter(isGraphVisible)
      .filter((atom) => state.graphTopic === "all" || atomTopics(atom).includes(state.graphTopic))
      .filter((atom) => state.graphCategory === "all" || atomCategory(atom) === state.graphCategory)
      .filter((atom) => state.graphKind === "all" || atom.kind === state.graphKind);
    if (!atoms.length) {
      $("#graph-count").textContent = "0 \u4e2a\u4e3b\u9898";
      setEmpty(empty, true);
      return;
    }

    const grouped = new Map();
    atoms.forEach((atom) => {
      const category = state.graphTopic === "all" ? atomTopic(atom) : state.graphTopic;
      if (!grouped.has(category)) grouped.set(category, []);
      grouped.get(category).push(atom);
    });
    const groups = Array.from(grouped.entries())
      .map(([name, members]) => ({ name, members }))
      .sort((a, b) => b.members.length - a.members.length || a.name.localeCompare(b.name, "zh-CN"));

    const rows = groups.map((group) => group.name);
    const data = [];
    groups.forEach((group) => {
      group.members.forEach((atom) => {
        const activity = memoryActivity(atom);
        data.push({
          value: [new Date(atom.recorded_at).getTime(), group.name, activity.score],
          id: atom.id,
          text: atom.text,
          category: group.name,
          kind: atom.kind,
          activity,
          itemStyle: {
            color: KIND_META[atom.kind] ? KIND_META[atom.kind].color : KIND_META.note.color,
            borderColor: atom.visibility === "global" ? getCssVar("--accent") : getCssVar("--surface"),
            borderWidth: atom.visibility === "global" ? 2.5 : 1.5,
          },
        });
      });
    });

    if (typeof echarts === "undefined") {
      showToast("图表组件未加载。");
      return;
    }

    const actualTimes = data.map((item) => item.value[0]);
    const minTime = Math.min(...actualTimes);
    const maxTime = Math.max(...actualTimes);
    const timeSpan = Math.max(1, maxTime - minTime);
    const jitterStep = Math.max(750, Math.min(45000, timeSpan / Math.max(1, data.length)));
    data.forEach((item, index) => {
      item.actualTime = item.value[0];
      item.value[0] = item.actualTime + (index - (data.length - 1) / 2) * jitterStep;
    });

    setEmpty(empty, false);
    $("#graph-count").textContent = groups.length + " \u4e2a\u4e3b\u9898 \u00b7 " + atoms.length + " \u4e2a\u6d3b\u8dc3\u8bb0\u5fc6";
    const chart = echarts.init(holder, null, { renderer: "canvas" });
    chart.setOption({
      animationDuration: 350,
      textStyle: {
        color: getCssVar("--text"),
        fontFamily: '"Segoe UI", "Microsoft YaHei", sans-serif',
      },
      grid: { left: 210, right: 28, top: 18, bottom: 42, containLabel: true },
      tooltip: {
        trigger: "item",
        backgroundColor: getCssVar("--surface-raised"),
        borderColor: getCssVar("--line"),
        textStyle: { color: getCssVar("--text"), fontSize: 12 },
        formatter: (params) => {
          const datum = params.data;
          const date = new Date(datum.actualTime || datum.value[0]).toLocaleString("zh-CN", {
            year: "numeric", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit",
          });
          return (
            "<b>" + esc(datum.category) + "</b><br/>" +
            esc(date) + " · 活跃度 " + formatConfidence(Math.min(1, datum.value[2])) + "<br/><br/>" +
            esc(datum.text)
          );
        },
      },
      xAxis: {
        type: "time",
        axisLine: { show: false },
        axisTick: { show: false },
        splitLine: { show: false },
        axisLabel: {
          color: getCssVar("--muted"),
          fontSize: 11.5,
          hideOverlap: true,
          formatter: (value) => {
            if (timeSpan <= 24 * 60 * 60 * 1000) {
              return new Date(value).toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit" });
            }
            return new Date(value).toLocaleDateString("zh-CN", { month: "2-digit", day: "2-digit" });
          },
        },
      },
      yAxis: {
        type: "category",
        data: rows,
        axisLine: { show: false },
        axisTick: { show: false },
        splitLine: {
          show: true,
          lineStyle: { color: getCssVar("--line"), type: "dashed" },
        },
        axisLabel: {
          color: getCssVar("--text-soft"),
          fontSize: 12,
          width: 190,
          overflow: "truncate",
        },
      },
      series: [
        {
          name: "记忆",
          type: "scatter",
          data,
          symbolSize: (value) => 7 + Math.sqrt(Math.min(1, Math.max(0, value[2]) / 2.4)) * 12,
          emphasis: {
            scale: 1.5,
            itemStyle: { borderColor: getCssVar("--text"), borderWidth: 2 },
          },
        },
      ],
    });

    chart.on("click", (params) => {
      if (params.data && params.data.id) openDetail(params.data.id);
    });
    state.graphChart = chart;
  }

  function initTheme() {
    const stored = localStorage.getItem("memory-theme");
    const preferred = window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
    setTheme(stored === "dark" || stored === "light" ? stored : preferred);
  }

  function currentTheme() {
    return document.documentElement.getAttribute("data-theme") === "dark" ? "dark" : "light";
  }

  function setTheme(theme) {
    document.documentElement.setAttribute("data-theme", theme);
    localStorage.setItem("memory-theme", theme);
    const button = $("#theme-toggle");
    if (button) {
      button.title = theme === "dark" ? "切换浅色模式" : "切换深色模式";
      button.setAttribute("aria-label", button.title);
    }
    if (state.view === "graph" && state.atoms.length) {
      window.requestAnimationFrame(renderGraph);
    }
  }

  function kindClass(kind) {
    return KIND_META[kind] ? "kind-" + kind : "kind-note";
  }

  function kindLabel(kind) {
    return KIND_META[kind] ? KIND_META[kind].label : "笔记";
  }

  function atomCategory(atom) {
    const subject = atom.claim && atom.claim.subject;
    return (subject && (subject.name || subject.id)) || "未分类";
  }

  function atomTopics(atom) {
    const raw = atom.claim && atom.claim.qualifiers ? atom.claim.qualifiers.topics : "";
    const values = Array.isArray(raw) ? raw : String(raw || "").split(",");
    return values.map((value) => String(value).trim()).filter(Boolean);
  }

  function atomTopic(atom) {
    const topics = atomTopics(atom);
    return topics.length ? topics[0] : "\u672a\u5206\u7c7b";
  }

  function isGraphVisible(atom) {
    if (!atom || atom.status !== "active") return false;
    const now = Date.now();
    const expires = atom.expires_at ? Date.parse(atom.expires_at) : NaN;
    if (Number.isFinite(expires) && expires <= now) return false;
    const validTo = atom.valid_to ? Date.parse(atom.valid_to) : NaN;
    if (Number.isFinite(validTo) && validTo <= now) return false;
    return true;
  }

  function activityLabel(score) {
    if (score >= 1.0) return "高活跃";
    if (score >= 0.5) return "活跃";
    return "冷却中";
  }

  function memoryActivity(atom) {
    const reference = atom.last_accessed || atom.recorded_at;
    const parsed = Date.parse(reference);
    const days = Number.isFinite(parsed) ? Math.max(0, (Date.now() - parsed) / 86400000) : 0;
    const decay = Math.min(1.5, Math.max(0.3, 0.3 + 1.2 * Math.exp(-days / 30)));
    const importance = Math.min(1, Math.max(0, Number(atom.importance) || 0.5));
    const access = Math.max(0, Number(atom.access_count) || 0);
    return {
      score: importance * decay * (1 + Math.log1p(access) * 0.18),
      decay,
      days,
      access,
    };
  }

  function statusClass(status) {
    return "status-" + (STATUS_ORDER.includes(status) ? status : "expired");
  }

  function entityLabel(entity) {
    if (!entity) return "";
    return entity.name || entity.id || "";
  }

  function objectLabel(object) {
    if (!object) return "";
    if (object.literal) return object.literal;
    if (object.entity) return object.entity.name || object.entity.id || "";
    return "";
  }

  function formatConfidence(value) {
    if (typeof value !== "number" || Number.isNaN(value)) return "—";
    return Math.round(value * 100) + "%";
  }

  function formatDate(value) {
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return "—";
    return date.toLocaleString("zh-CN", { year: "numeric", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  }

  function relativeTime(value) {
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return "—";
    const seconds = Math.round((date.getTime() - Date.now()) / 1000);
    const abs = Math.abs(seconds);
    const units = [
      ["year", 31536000],
      ["month", 2592000],
      ["day", 86400],
      ["hour", 3600],
      ["minute", 60],
    ];
    for (const [unit, size] of units) {
      if (abs >= size) {
        const amount = Math.round(seconds / size);
        return new Intl.RelativeTimeFormat("zh-CN", { numeric: "auto" }).format(amount, unit);
      }
    }
    return "刚刚";
  }

  function shortId(value) {
    if (!value) return "—";
    return value.length > 14 ? value.slice(0, 10) + "…" : value;
  }

  function truncate(value, max) {
    if (!value) return "";
    return value.length > max ? value.slice(0, max - 1) + "…" : value;
  }

  function statusLabel(status) {
    const labels = {
      active: "活跃",
      superseded: "已取代",
      expired: "已过期",
      deleted: "已删除",
      candidate: "候选",
    };
    return labels[status] || status;
  }

  function eventLabel(type) {
    const labels = {
      created: "创建",
      updated: "更新",
      superseded: "取代",
      deleted: "删除",
      expired: "过期",
      accessed: "访问",
      restored: "恢复",
    };
    return labels[type] || type || "事件";
  }

  function trustLabel(value) {
    const labels = {
      user: "用户",
      tool: "工具",
      external: "外部",
      derived: "派生",
    };
    return labels[value] || value || "—";
  }

  function visibilityLabel(value) {
    const labels = {
      private: "私有",
      namespace: "命名空间",
      global: "全局",
    };
    return labels[value] || value || "—";
  }

  function titleCase(value) {
    return value ? value.charAt(0).toUpperCase() + value.slice(1) : "";
  }

  function numberOr(value, fallback) {
    return typeof value === "number" && !Number.isNaN(value) ? value : fallback;
  }

  function formatNumber(value) {
    return new Intl.NumberFormat("zh-CN").format(value);
  }

  function getCssVar(name) {
    return getComputedStyle(document.documentElement).getPropertyValue(name).trim() || "#888";
  }

  function esc(value) {
    return String(value == null ? "" : value)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;")
      .replace(/'/g, "&#39;");
  }
})();
