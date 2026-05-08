const form = document.getElementById("itemForm");
const itemIdInput = document.getElementById("itemId");
const formTitle = document.getElementById("formTitle");
const submitButton = document.getElementById("submitButton");
const cancelEditButton = document.getElementById("cancelEditButton");
const categoryGrid = document.getElementById("categoryGrid");
const statsGrid = document.getElementById("statsGrid");
const liveIndicator = document.getElementById("liveIndicator");
const statTemplate = document.getElementById("statTemplate");
const cardTemplate = document.getElementById("cardTemplate");

const CATEGORY_ORDER = [
  "Cell Gap",
  "MCPD",
  "光学测试",
  "其他",
  "TFT单腔探针台",
  "TFT多腔探针台",
];

let dragging = null;
let pollTimer = null;
let currentEditId = null;

function setLiveStatus(text, offline = false) {
  if (!liveIndicator) return;
  liveIndicator.textContent = text;
  liveIndicator.classList.toggle("offline", offline);
}

function normalizeDashboard(data) {
  const categoryMap = new Map((data?.categories || []).map((item) => [item.name, item]));
  const categories = CATEGORY_ORDER.map((name) => {
    const existing = categoryMap.get(name);
    return {
      name,
      running: Array.isArray(existing?.running) ? existing.running : [],
      queued: Array.isArray(existing?.queued) ? existing.queued : [],
    };
  });
  return {
    categories,
    stats: Array.isArray(data?.stats) ? data.stats : [],
  };
}

function renderDashboard(data) {
  const normalized = normalizeDashboard(data);
  renderStats(normalized.stats);
  renderCategories(normalized.categories);
}

function renderStats(stats) {
  statsGrid.innerHTML = "";
  stats.forEach((stat) => {
    const node = statTemplate.content.firstElementChild.cloneNode(true);
    node.querySelector(".stat-title").textContent = stat.label;
    node.querySelector(".stat-total").textContent = `总数 ${stat.total}`;
    const list = node.querySelector(".stat-list");
    CATEGORY_ORDER.forEach((name) => {
      const row = document.createElement("div");
      row.className = "stat-row";
      row.innerHTML = `<span>${name}</span><strong>${stat.counts?.[name] ?? 0}</strong>`;
      list.appendChild(row);
    });
    statsGrid.appendChild(node);
  });
}

function renderCategories(categories) {
  categories.forEach((category) => {
    const panel = categoryGrid.querySelector(`[data-category="${category.name}"]`);
    if (!panel) return;
    panel.querySelector(".running-count").textContent = String(category.running.length);
    panel.querySelector(".queued-count").textContent = String(category.queued.length);
    renderList(panel.querySelector(".running-list"), category.running, category.name, "running");
    renderList(panel.querySelector(".queued-list"), category.queued, category.name, "queued");
  });
}

function renderList(container, items, testType, status) {
  container.innerHTML = "";

  if (!items.length) {
    const empty = document.createElement("div");
    empty.className = "empty";
    empty.textContent = status === "running" ? "当前没有我在测的项目" : "当前没有排队中的项目";
    container.appendChild(empty);
    return;
  }

  items.forEach((item) => {
    const node = cardTemplate.content.firstElementChild.cloneNode(true);
    node.dataset.id = item.id;
    node.dataset.status = status;
    node.dataset.testType = testType;

    node.querySelector(".item-name").textContent = item.name;
    node.querySelector(".item-sample").textContent = `样本编号：${item.sample_no || ""}`;

    const statusPill = node.querySelector(".status-pill");
    statusPill.textContent = status === "running" ? "在测" : "排队";
    statusPill.classList.add(status);

    node.querySelector(".item-meta").textContent = `检测类型：${item.test_type || testType} / 顺位：${item.priority ?? "-"}`;
    node.querySelector(".item-desc").textContent = item.description || "暂无备注";

    const actions = node.querySelector(".actions");
    actions.appendChild(actionButton("修改", "secondary", () => startEditing(item)));
    actions.appendChild(actionButton("删除", "", async () => {
      await deleteItem(item.id, item.name);
    }));

    if (status === "queued") {
      actions.appendChild(actionButton("开始测试", "success", async () => {
        await itemAction(item.id, "start");
      }));
    } else {
      actions.appendChild(actionButton("转回排队", "secondary", async () => {
        await itemAction(item.id, "queue");
      }));
      actions.appendChild(actionButton("完成", "success", async () => {
        await itemAction(item.id, "complete");
      }));
    }

    node.addEventListener("dragstart", () => {
      dragging = { id: item.id, testType, status };
      node.classList.add("dragging");
    });

    node.addEventListener("dragend", () => {
      dragging = null;
      node.classList.remove("dragging");
    });

    node.addEventListener("dragover", (event) => {
      event.preventDefault();
    });

    node.addEventListener("drop", async (event) => {
      event.preventDefault();
      if (!dragging || dragging.id === item.id || dragging.status !== status || dragging.testType !== testType) {
        return;
      }
      await reorderWithinList(testType, status, dragging.id, item.id);
    });

    container.appendChild(node);
  });
}

function actionButton(label, extraClass, handler) {
  const button = document.createElement("button");
  button.type = "button";
  button.className = `action-btn ${extraClass}`.trim();
  button.textContent = label;
  button.addEventListener("click", handler);
  return button;
}

function resetFormState() {
  currentEditId = null;
  itemIdInput.value = "";
  form.reset();
  form.elements.test_type.value = "Cell Gap";
  formTitle.textContent = "新增测试项目";
  submitButton.textContent = "加入排队项目";
  cancelEditButton.classList.add("hidden");
}

function startEditing(item) {
  currentEditId = item.id;
  itemIdInput.value = String(item.id);
  form.elements.name.value = item.name || "";
  form.elements.sample_no.value = item.sample_no || "";
  form.elements.test_type.value = item.test_type || "Cell Gap";
  form.elements.description.value = item.description || "";
  formTitle.textContent = "修改测试项目";
  submitButton.textContent = "保存修改";
  cancelEditButton.classList.remove("hidden");
  window.scrollTo({ top: 0, behavior: "smooth" });
}

async function fetchDashboard() {
  const response = await fetch("/api/dashboard", { cache: "no-store" });
  if (response.status === 401) {
    window.location.href = "/login";
    return null;
  }
  if (!response.ok) {
    alert(`获取数据失败：${await response.text()}`);
    return null;
  }
  return response.json();
}

async function itemAction(id, action) {
  const response = await fetch(`/api/items/${id}/${action}`, { method: "POST" });
  if (response.status === 401) {
    window.location.href = "/login";
    return;
  }
  if (!response.ok) {
    alert(`操作失败：${await response.text()}`);
    return;
  }
  renderDashboard(await response.json());
}

async function deleteItem(id, name) {
  if (!window.confirm(`确定删除项目“${name}”吗？`)) {
    return;
  }

  const response = await fetch(`/api/items/${id}`, { method: "DELETE" });
  if (response.status === 401) {
    window.location.href = "/login";
    return;
  }
  if (!response.ok) {
    alert(`删除失败：${await response.text()}`);
    return;
  }

  if (currentEditId === id) {
    resetFormState();
  }
  renderDashboard(await response.json());
}

async function reorderWithinList(testType, status, draggingId, targetId) {
  const cards = [...document.querySelectorAll(`.item-card[data-test-type="${testType}"][data-status="${status}"]`)];
  const ids = cards.map((card) => Number(card.dataset.id));
  const from = ids.indexOf(Number(draggingId));
  const to = ids.indexOf(Number(targetId));
  if (from === -1 || to === -1) {
    return;
  }

  ids.splice(to, 0, ids.splice(from, 1)[0]);

  const response = await fetch("/api/items/reorder", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ids, status, test_type: testType }),
  });
  if (!response.ok) {
    alert(`排序失败：${await response.text()}`);
    return;
  }
  renderDashboard(await response.json());
}

form?.addEventListener("submit", async (event) => {
  event.preventDefault();

  const payload = Object.fromEntries(new FormData(form).entries());
  delete payload.item_id;

  const editing = Boolean(currentEditId);
  const response = await fetch(editing ? `/api/items/${currentEditId}` : "/api/items", {
    method: editing ? "PUT" : "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });

  if (response.status === 401) {
    window.location.href = "/login";
    return;
  }
  if (!response.ok) {
    alert(`${editing ? "修改" : "新增"}失败：${await response.text()}`);
    return;
  }

  resetFormState();
  renderDashboard(await response.json());
});

cancelEditButton?.addEventListener("click", () => {
  resetFormState();
});

function connectEvents() {
  const stream = new EventSource("/api/events");

  stream.onmessage = (event) => {
    setLiveStatus("实时连接中");
    renderDashboard(JSON.parse(event.data));
  };

  stream.onerror = () => {
    setLiveStatus("实时连接断开，自动刷新中", true);
    stream.close();
    setTimeout(connectEvents, 1500);
  };
}

function startPolling() {
  if (pollTimer) {
    clearInterval(pollTimer);
  }
  pollTimer = setInterval(async () => {
    const data = await fetchDashboard();
    if (data) {
      renderDashboard(data);
    }
  }, 5000);
}

async function init() {
  resetFormState();
  renderDashboard({ categories: [], stats: [] });
  const data = await fetchDashboard();
  if (data) {
    renderDashboard(data);
  }
  setLiveStatus("实时连接中");
  connectEvents();
  startPolling();
}

init();
