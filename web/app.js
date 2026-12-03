"use strict";

const find = (id) => document.getElementById(id);
const rows = new Map();
const states = ["已暂停", "等待校验", "校验中", "排队中", "下载中", "等待做种", "做种中"];
let selected = null;
let renderedFiles = "";
let refreshing = false;
let pendingRefresh = false;
let videoRequest;
const archiveViews = new Map();
let activeTasks = false;

async function api(url, body, timeout = 15000) {
  const options = body === undefined ? {} : {
    method: "POST",
    headers: { "X-Cloud-BT": "1" },
    body,
  };
  const response = await fetch(url, { ...options, signal: AbortSignal.timeout(timeout) });
  if (response.status === 204) return;
  const data = await response.json();
  if (!response.ok) {
    const error = new Error(data.error || "请求失败");
    error.status = response.status;
    throw error;
  }
  return data;
}

function notice(message, isError = false, id = "notice") {
  const element = find(id);
  element.textContent = message;
  element.hidden = message === "";
  element.classList.toggle("error", isError);
}

function size(bytes) {
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let index = 0;
  while (bytes >= 1024 && index < units.length - 1) {
    bytes /= 1024;
    index++;
  }
  return bytes.toFixed(index === 0 ? 0 : 1) + " " + units[index];
}

function percent(progress) {
  return (progress * 100).toFixed(1) + "%";
}

function taskURL(hash, suffix) {
  return "/api/tasks/" + encodeURIComponent(hash) + "/" + suffix;
}

function closeFiles() {
  find("video-preview").close();
  archiveViews.clear();
  selected = null;
  renderedFiles = "";
  find("files").replaceChildren();
  find("file-panel").hidden = true;
}

async function showFiles(task) {
  archiveViews.clear();
  selected = task;
  renderedFiles = "";
  find("files").replaceChildren();
  find("file-task").textContent = task.name;
  find("file-panel").hidden = false;
  find("file-panel").scrollIntoView({ block: "nearest" });
  await refresh();
}

function stopVideo() {
  videoRequest?.abort();
  videoRequest = undefined;
  const player = find("video-player");
  const video = player.querySelector("video");
  if (video) {
    video.pause();
    video.removeAttribute("src");
    video.load();
    player.replaceChildren();
  }
}

async function playVideo(url, mode) {
  stopVideo();
  const request = new AbortController();
  videoRequest = request;
  const status = (message, isError = false) => notice(message, isError, "video-status");
  status(mode === "direct" ? "正在加载视频…" : "正在准备视频…");
  const source = new URL(url, window.location.href);
  if (mode !== "direct") {
    source.searchParams.set("transcode", "1");
    if (mode === "reencode") source.searchParams.set("reencode", "1");
    try {
      const signal = AbortSignal.any([request.signal, AbortSignal.timeout(15000)]);
      const response = await fetch(source, { method: "HEAD", signal });
      if (request.signal.aborted) return;
      if (!response.ok) {
        const messages = {
          429: "当前转码任务已满，请稍后重试。",
          503: "服务器需要安装 FFmpeg 才能预览此视频。",
        };
        const message = messages[response.status] || "视频文件暂时无法预览。";
        status(message, true);
        return;
      }
    } catch {
      if (!request.signal.aborted) status("无法连接到视频预览服务。", true);
      return;
    }
  }
  const video = document.createElement("video");
  video.controls = true;
  video.playsInline = true;
  video.preload = "auto";
  video.addEventListener("loadeddata", () => {
    if (!request.signal.aborted) status("");
  });
  video.addEventListener("error", () => {
    if (request.signal.aborted) return;
    if (mode !== "reencode") {
      void playVideo(url, mode === "direct" ? "compatible" : "reencode");
      return;
    }
    status("转码播放失败。请稍后重试，或下载原文件播放。", true);
  });
  find("video-player").append(video);
  video.src = source;
  video.play().catch(() => {});
}

function openVideo(file, url) {
  find("video-name").textContent = file.name;
  find("video-preview").showModal();
  void playVideo(url, file.directPreview ? "direct" : "compatible");
}

async function taskAction(button, hash, action) {
  if (action === "remove" && !window.confirm("删除此任务及服务器上的下载文件和解压文件？此操作无法撤销。")) return;
  button.disabled = true;
  try {
    await api(taskURL(hash, action), "");
    notice(action === "remove" ? "已删除任务及相关文件" : "已更新任务状态");
    await refresh();
  } catch (error) {
    notice(error.message, true);
  } finally {
    button.disabled = false;
  }
}

function newRow(task) {
  const element = find("task-row").content.firstElementChild.cloneNode(true);
  const row = {
    element,
    task,
    name: element.querySelector("[data-name]"),
    detail: element.querySelector("[data-detail]"),
    error: element.querySelector("[data-error]"),
    progress: element.querySelector("progress"),
    toggle: element.querySelector('[data-action="toggle"]'),
  };
  const remove = element.querySelector('[data-action="remove"]');
  remove.addEventListener("click", () => taskAction(remove, row.task.hashString, "remove"));
  row.toggle.addEventListener("click", () => {
    taskAction(row.toggle, row.task.hashString, row.task.status === 0 ? "resume" : "pause");
  });
  element.querySelector('[data-action="files"]').addEventListener("click", () => showFiles(row.task));
  find("tasks").append(element);
  return row;
}

function renderTasks(tasks) {
  activeTasks = tasks.some(task => (task.status >= 1 && task.status <= 5) || task.rateUpload > 0);
  const hashes = new Set();
  for (const task of tasks) {
    const hash = task.hashString;
    hashes.add(hash);
    const row = rows.get(hash) || newRow(task);
    rows.set(hash, row);
    row.task = task;
    row.name.textContent = task.name;
    row.progress.value = task.percentDone * 100;
    const state = task.diskState || (task.metadataPercentComplete < 1 && task.status !== 0
      ? "正在获取种子信息" : (states[task.status] || "状态未知"));
    row.detail.textContent = [
      state, percent(task.percentDone), size(task.totalSize),
      "下载 " + size(task.rateDownload) + "/s", "上传 " + size(task.rateUpload) + "/s",
    ].join(" · ");
    row.error.textContent = task.errorString;
    row.error.hidden = task.errorString === "";
    row.toggle.textContent = task.status === 0 ? "继续" : "暂停";
  }
  for (const [hash, row] of rows) {
    if (hashes.has(hash)) continue;
    row.element.remove();
    rows.delete(hash);
  }
  find("task-count").textContent = tasks.length + " 项";
  find("empty").hidden = tasks.length !== 0;
  if (selected && !hashes.has(selected.hashString)) closeFiles();
}

async function renderFiles(task) {
  const files = await api(taskURL(task.hashString, "files")) || [];
  if (selected !== task) return;
  const snapshot = JSON.stringify(files);
  if (snapshot === renderedFiles) return;
  renderedFiles = snapshot;
  const list = find("files");
  list.replaceChildren();
  if (files.length === 0) {
    const message = document.createElement("li");
    message.textContent = "等待种子文件列表";
    list.append(message);
  }
  files.forEach((file, index) => {
    const row = document.createElement("li");
    row.className = "file";
    const name = document.createElement("span");
    name.textContent = file.name;
    const detail = document.createElement("span");
    detail.textContent = size(file.length);
    row.append(name, detail);
    if (file.bytesCompleted === file.length) {
      const actions = document.createElement("div");
      actions.className = "file-actions";
      const url = taskURL(task.hashString, "files/" + index);
      appendFileActions(actions, file, url, url + "/preview");
      row.append(actions);
      if (file.archive) {
        attachArchiveView(row, actions, file, url + "/archive");
      }
    } else {
      const progress = document.createElement("span");
      progress.textContent = percent(file.bytesCompleted / file.length);
      row.append(progress);
    }
    list.append(row);
  });
}

function appendFileActions(actions, file, downloadURL, previewURL) {
  if (file.preview) {
    const preview = document.createElement("button");
    preview.type = "button";
    preview.className = "secondary";
    preview.textContent = "预览";
    preview.setAttribute("aria-label", "预览 " + file.name);
    preview.addEventListener("click", () => openVideo(file, previewURL));
    actions.append(preview);
  }
  const link = document.createElement("a");
  link.href = downloadURL;
  link.textContent = "下载";
  link.setAttribute("aria-label", "下载 " + file.name);
  actions.append(link);
}

function attachArchiveView(row, actions, file, url) {
  let view = archiveViews.get(url);
  if (!view) {
    const details = document.createElement("details");
    details.className = "archive-results";
    const summary = document.createElement("summary");
    summary.textContent = "解压文件";
    const status = document.createElement("p");
    status.className = "detail";
    status.setAttribute("role", "status");
    const list = document.createElement("ul");
    list.className = "archive-tree";
    details.append(summary, status, list);
    view = { details, status, list, done: false, pending: false };
    archiveViews.set(url, view);
    details.addEventListener("toggle", () => {
      if (details.open && !view.done && !view.pending) void loadArchive(url, view);
    });
  }
  const extract = document.createElement("button");
  extract.type = "button";
  extract.className = "secondary";
  extract.textContent = "解压";
  extract.setAttribute("aria-label", "解压 " + file.name);
  view.button = extract;
  extract.hidden = file.archiveState === "done" || view.done;
  extract.disabled = view.pending;
  extract.addEventListener("click", () => {
    view.details.open = true;
    void loadArchive(url, view, true);
  });
  actions.append(extract);
  if (file.archiveState === "running") {
    view.details.open = true;
    if (!view.pending && !view.done) void loadArchive(url, view);
  }
  view.details.hidden = !file.archiveState && !view.details.open && !view.done;
  row.append(view.details);
}

async function loadArchive(url, view, start = false) {
  view.pending = true;
  view.button.disabled = true;
  view.details.hidden = false;
  view.status.classList.remove("error");
  view.status.textContent = start ? "正在启动解压…" : "正在读取解压文件…";
  try {
    let result = await api(url, start ? "" : undefined);
    while (archiveViews.get(url) === view && result.state === "running") {
      view.status.textContent = "服务器正在解压…";
      await new Promise((resolve) => setTimeout(resolve, 1400));
      if (archiveViews.get(url) !== view) return;
      result = await api(url);
    }
    if (archiveViews.get(url) !== view) return;
    if (result.state !== "done") throw new Error(result.error || "解压已中断，请重试");
    renderArchiveTree(url, view.list, result.files || []);
    view.done = true;
    view.status.textContent = view.list.childElementCount ? "" : "解压目录为空";
    view.button.hidden = true;
  } catch (error) {
    if (archiveViews.get(url) !== view) return;
    view.status.textContent = error.message;
    view.status.classList.add("error");
  } finally {
    view.pending = false;
    view.button.disabled = false;
  }
}

function renderArchiveTree(url, list, files) {
  list.replaceChildren();
  const folders = new Map([["", list]]);
  for (const file of files) {
    const separator = file.name.lastIndexOf("/");
    const parent = folders.get(file.name.slice(0, Math.max(0, separator)));
    const label = file.name.slice(separator + 1);
    const row = document.createElement("li");
    if (file.directory) {
      const folder = document.createElement("details");
      const summary = document.createElement("summary");
      summary.textContent = label + "/";
      const children = document.createElement("ul");
      children.className = "archive-tree";
      folder.append(summary, children);
      row.append(folder);
      folders.set(file.name, children);
    } else {
      row.className = "file";
      const name = document.createElement("span");
      name.textContent = label;
      const detail = document.createElement("span");
      detail.textContent = size(file.size);
      const actions = document.createElement("div");
      actions.className = "file-actions";
      const query = "?" + new URLSearchParams({ path: file.name });
      appendFileActions(actions, file, url + "/download" + query, url + "/preview" + query);
      row.append(name, detail, actions);
    }
    parent.append(row);
  }
}

async function refresh() {
  if (refreshing) {
    pendingRefresh = true;
    return;
  }
  refreshing = true;
  try {
    renderTasks(await api("/api/tasks") || []);
    find("connection").textContent = "已连接";
    if (selected) await renderFiles(selected);
  } catch (error) {
    find("connection").textContent = error.message;
  } finally {
    refreshing = false;
    if (pendingRefresh) {
      pendingRefresh = false;
      void refresh();
    }
  }
}

async function refreshPeerPort() {
  try {
    const { port } = await api("/api/peer-port");
    find("peer-port").textContent = port;
  } catch {
    find("peer-port").textContent = "暂不可用";
  }
}

async function refreshDiskSpace() {
  const disk = find("disk-space");
  try {
    const { available, total } = await api("/api/disk-space");
    const low = available < 1024 ** 3 || (total > 0 && available / total < 0.05);
    disk.textContent = size(available) + " / " + size(total) + (low ? " · 空间不足" : "");
    disk.classList.toggle("error", low);
  } catch {
    disk.textContent = "暂不可用";
    disk.classList.remove("error");
  }
}

function pollWhenVisible(update, delay) {
  let timer;
  let running = false;
  async function poll() {
    if (document.hidden || running) return;
    running = true;
    try {
      await update();
    } finally {
      running = false;
      if (!document.hidden) timer = setTimeout(poll, delay());
    }
  }
  document.addEventListener("visibilitychange", () => {
    clearTimeout(timer);
    void poll();
  });
  void poll();
}

const downloadForm = find("download-form");
const magnetInput = find("magnet");
const torrentInput = find("torrent");
const chooseTorrent = find("choose-torrent");
const clearTorrent = find("clear-torrent");
const addDownload = find("add-download");
const downloadInputs = [magnetInput, torrentInput, chooseTorrent, clearTorrent, addDownload];

function renderDownloadSource() {
  const file = torrentInput.files[0];
  magnetInput.hidden = Boolean(file);
  find("selected-torrent").hidden = !file;
  find("torrent-name").textContent = file?.name || "";
}

chooseTorrent.addEventListener("click", () => torrentInput.click());
torrentInput.addEventListener("change", () => {
  renderDownloadSource();
  notice("");
});
clearTorrent.addEventListener("click", () => {
  torrentInput.value = "";
  renderDownloadSource();
  notice("");
  magnetInput.focus();
});

downloadForm.addEventListener("submit", async (event) => {
  event.preventDefault();
  if (addDownload.disabled) return;

  const file = torrentInput.files[0];
  const source = file || magnetInput.value.trim();
  if (!source) {
    notice("请粘贴磁力链接或选择种子文件", true);
    magnetInput.focus();
    return;
  }
  if (file && file.size > 8 * 1024 * 1024) {
    notice("种子文件大小上限为 8 MiB", true);
    return;
  }

  for (const input of downloadInputs) input.disabled = true;
  notice("");
  try {
    const task = await api(file ? "/api/torrent" : "/api/magnet", source);
    downloadForm.reset();
    renderDownloadSource();
    notice("已添加任务 " + task.name);
    void refresh();
  } catch (error) {
    notice(error.message, true);
    if (error.status === 507) void refresh();
  } finally {
    for (const input of downloadInputs) input.disabled = false;
  }
});
find("close-files").addEventListener("click", closeFiles);
find("close-video").addEventListener("click", () => find("video-preview").close());
find("video-preview").addEventListener("close", stopVideo);

function initTrackerSettings() {
  const servers = find("tracker-list");
  const saveServers = find("save-trackers");
  const subscriptionURL = find("subscription-url");
  const addSubscription = find("add-subscription");
  const refreshSubscriptions = find("refresh-subscriptions");
  const list = find("subscriptions");
  const dateFormat = new Intl.DateTimeFormat("zh-CN", { dateStyle: "medium", timeStyle: "short" });
  let subscriptions = [];
  let lastRendered = "";
  let ready = false;
  let busy = false;
  let reading = false;
  let revision = 0;

  function setControls() {
    for (const control of [servers, saveServers, subscriptionURL, addSubscription]) {
      control.disabled = busy || !ready;
    }
    refreshSubscriptions.disabled = busy || !ready || subscriptions.length === 0;
    for (const button of list.querySelectorAll("[data-remove]")) button.disabled = busy;
  }

  function renderSubscriptions(items) {
    subscriptions = items || [];
    setControls();
    const next = JSON.stringify(subscriptions);
    if (next === lastRendered) return;
    lastRendered = next;
    const expanded = new Map([...list.querySelectorAll("details:not([hidden])")]
      .map(node => [node.dataset.id, node.open]));
    find("subscription-empty").hidden = subscriptions.length > 0;
    const rows = subscriptions.map(feed => {
      const row = find("subscription-row").content.firstElementChild.cloneNode(true);
      row.querySelector("[data-url]").textContent = feed.url;
      const status = [];
      if (feed.lastSuccess) status.push("上次成功 " + dateFormat.format(new Date(feed.lastSuccess)));
      if (feed.error && feed.lastAttempt) status.push("上次尝试 " + dateFormat.format(new Date(feed.lastAttempt)));
      row.querySelector("[data-status]").textContent = status.join(" · ") || "等待更新";
      const error = row.querySelector("[data-error]");
      error.hidden = !feed.error;
      error.textContent = feed.error ? "更新失败 · " + feed.error : "";
      const results = row.querySelector("[data-results]");
      results.hidden = feed.addresses.length === 0;
      results.open = expanded.get(feed.id) ?? feed.addresses.length > 0;
      results.dataset.id = feed.id;
      results.querySelector("summary").textContent = "查看已获取的 " + feed.addresses.length + " 个地址";
      const addresses = feed.addresses.map(address => {
        const item = document.createElement("li");
        item.textContent = address;
        return item;
      });
      results.querySelector("ul").replaceChildren(...addresses);
      const remove = row.querySelector("[data-remove]");
      remove.disabled = busy;
      remove.setAttribute("aria-label", "移除订阅 " + feed.url);
      remove.addEventListener("click", () => {
        void changeSettings("/api/trackers/subscriptions/" + encodeURIComponent(feed.id) + "/remove",
          "", "subscription-notice", () => "已移除订阅");
      });
      return row;
    });
    list.replaceChildren(...rows);
  }

  async function readSettings() {
    if (reading || busy) return;
    reading = true;
    const requestRevision = revision;
    try {
      const settings = await api("/api/trackers");
      if (requestRevision !== revision) return;
      if (!ready) {
        servers.value = settings.trackers;
        ready = true;
        notice("", false, "tracker-notice");
      }
      renderSubscriptions(settings.subscriptions);
    } catch (error) {
      if (!ready) notice(error.message, true, "tracker-notice");
    } finally {
      reading = false;
    }
  }

  async function changeSettings(path, body, statusId, onSuccess) {
    if (busy || !ready) return;
    busy = true;
    revision++;
    setControls();
    notice(path.endsWith("/refresh") ? "正在更新订阅…" : "", false, statusId);
    try {
      const settings = await api(path, body, 40000);
      renderSubscriptions(settings.subscriptions);
      const message = onSuccess(settings);
      notice([message, settings.applyError].filter(Boolean).join("。"), Boolean(settings.applyError), statusId);
    } catch (error) {
      notice(error.message, true, statusId);
    } finally {
      busy = false;
      setControls();
    }
  }

  find("tracker-form").addEventListener("submit", event => {
    event.preventDefault();
    void changeSettings("/api/trackers", servers.value, "tracker-notice", settings => {
      servers.value = settings.trackers;
      return "已保存服务器列表";
    });
  });
  find("subscription-form").addEventListener("submit", event => {
    event.preventDefault();
    void changeSettings("/api/trackers/subscriptions", subscriptionURL.value.trim(), "subscription-notice", () => {
      subscriptionURL.value = "";
      return "已添加订阅";
    });
  });
  refreshSubscriptions.addEventListener("click", () => {
    void changeSettings("/api/trackers/refresh", "", "subscription-notice", settings => {
      const failed = settings.subscriptions.filter(feed => feed.error).length;
      return failed ? "已更新 " + (settings.subscriptions.length - failed) + " 个，失败 " + failed + " 个" : "订阅已更新";
    });
  });
  pollWhenVisible(readSettings, () => 10000);
}

function initTransferSettings() {
  const fields = find("transfer-fields");
  const dht = find("transfer-dht");
  const antiLeech = find("transfer-anti-leech");
  const encryption = find("transfer-encryption");
  const utp = find("transfer-utp");

  function showSettings(settings) {
    dht.checked = settings.dht;
    antiLeech.checked = settings.antiLeech;
    encryption.value = settings.encryption;
    utp.checked = settings.utp;
    find("transfer-rules").textContent = settings.rules > 0
      ? "通过 IP 规则列表屏蔽已知异常节点。已载入 " + settings.rules + " 条规则。"
      : "通过 IP 规则列表屏蔽已知异常节点。首次开启时下载规则。";
  }

  async function load() {
    notice("正在读取传输设置…", false, "transfer-notice");
    try {
      showSettings(await api("/api/transfer"));
      fields.disabled = false;
      notice("", false, "transfer-notice");
    } catch (error) {
      notice(error.message, true, "transfer-notice");
    }
  }

  find("transfer-form").addEventListener("submit", async event => {
    event.preventDefault();
    if (fields.disabled) return;
    fields.disabled = true;
    notice("正在保存传输设置…", false, "transfer-notice");
    try {
      showSettings(await api("/api/transfer", JSON.stringify({
        dht: dht.checked, antiLeech: antiLeech.checked, encryption: encryption.value, utp: utp.checked,
      }), 40000));
      notice("传输设置已保存", false, "transfer-notice");
    } catch (error) {
      notice(error.message, true, "transfer-notice");
    } finally {
      fields.disabled = false;
    }
  });
  void load();
}

function showSettingsPage(name, id) {
  document.title = name + " · Cloud BT";
  find("dashboard").hidden = true;
  find("connection").hidden = true;
  find(id === "tracker-settings" ? "tracker-link" : "transfer-link").hidden = true;
  find("dashboard-link").hidden = false;
  find(id).hidden = false;
}

const activePanel = new URLSearchParams(location.search).get("panel");
if (activePanel === "trackers") {
  showSettingsPage("Tracker 设置", "tracker-settings");
  initTrackerSettings();
} else if (activePanel === "transfer") {
  showSettingsPage("传输", "transfer-settings");
  initTransferSettings();
} else {
  pollWhenVisible(refresh, () => activeTasks ? 3000 : 15000);
  pollWhenVisible(refreshPeerPort, () => 10000);
  pollWhenVisible(refreshDiskSpace, () => 30000);
}
