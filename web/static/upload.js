const $ = (id) => document.getElementById(id);
const sections = ["ready", "uploading", "success", "failed"];
let selection = null;
let controller = null;
let activeXHR = null;
let cancelled = false;
let dragDepth = 0;

function show(state) {
  for (const id of sections) $(id).hidden = id !== state;
}

function visibleFiles(files) {
  return files.filter(({ path }) => path.split("/").every((part) => part && !part.startsWith(".")));
}

function choose(files) {
  if (!files.length) {
    selection = null;
    $("error").textContent = "The folder contains no uploadable files. Choose a zip or a folder with files.";
    show("failed");
    return;
  }
  selection = files.length === 1 && files[0].path.toLowerCase().endsWith(".zip") && !files[0].path.includes("/")
    ? { zip: files[0].file, name: files[0].path }
    : { files, name: files.length === 1 ? files[0].path : `${files.length} files` };
  start();
}

function readEntries(reader) {
  return new Promise((resolve, reject) => reader.readEntries(resolve, reject));
}
function entryFile(entry) {
  return new Promise((resolve, reject) => entry.file(resolve, reject));
}
async function walk(entry, prefix = "") {
  if (entry.name.startsWith(".")) return [];
  const path = prefix + entry.name;
  if (entry.isFile) return [{ file: await entryFile(entry), path }];
  if (!entry.isDirectory) return [];
  const reader = entry.createReader();
  const files = [];
  while (true) {
    const entries = await readEntries(reader);
    if (!entries.length) break; // Chromium returns directories in batches.
    for (const child of entries) files.push(...await walk(child, path + "/"));
  }
  return files;
}

function formData() {
  const data = new FormData();
  if (selection.zip) data.append("file", selection.zip);
  else for (const { file, path } of selection.files) data.append("files", file, path);
  return data;
}

function upload(grant) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    activeXHR = xhr;
    xhr.open("POST", "/api/sites");
    xhr.setRequestHeader("Authorization", `Bearer ${grant}`);
    xhr.upload.onprogress = (event) => {
      if (!event.lengthComputable) return;
      $("progress").value = Math.round(100 * event.loaded / event.total);
      $("percent").textContent = `${$("progress").value}%`;
      $("upload-size").textContent = `${(event.loaded / 1048576).toFixed(1)} MB of ${(event.total / 1048576).toFixed(1)} MB`;
    };
    xhr.onload = () => {
      activeXHR = null;
      let response = {};
      try { response = JSON.parse(xhr.responseText); } catch { /* use generic error */ }
      if (xhr.status === 201 && response.id && response.url && response.expires_at) resolve(response);
      else reject({ status: xhr.status, message: response.error || "Upload failed. Please try again." });
    };
    xhr.onerror = () => { activeXHR = null; reject({ message: "Connection lost. Please try again." }); };
    xhr.onabort = () => { activeXHR = null; reject({ message: "Upload cancelled." }); };
    xhr.send(formData());
  });
}

async function start() {
  if (!selection) { show("ready"); return; }
  cancelled = false;
  const pending = new AbortController();
  controller = pending;
  $("upload-name").textContent = selection.name;
  $("upload-size").textContent = "";
  $("progress").value = 0;
  $("percent").textContent = "0%";
  show("uploading");
  try {
    for (let attempt = 0; attempt < 2; attempt++) {
      $("progress").value = 0;
      $("percent").textContent = "0%";
      const grantResponse = await fetch("/api/upload-grant", { signal: pending.signal, cache: "no-store" });
      if (!grantResponse.ok) throw new Error("Could not prepare the upload. Please try again.");
      const { grant } = await grantResponse.json();
      if (!grant) throw new Error("Could not prepare the upload. Please try again.");
      if (controller !== pending || cancelled) return;
      try {
        const result = await upload(grant);
        if (controller === pending && !cancelled) success(result);
        return;
      } catch (error) {
        if (controller !== pending || cancelled) return;
        if (error.status === 401 && attempt === 0) continue;
        throw error;
      }
    }
  } catch (error) {
    if (controller !== pending || cancelled) return;
    $("error").textContent = error.message || "Upload failed. Please try again.";
    show("failed");
  } finally {
    if (controller === pending) controller = null;
  }
}

function success(result) {
  const parts = result.id.split("-");
  const suffix = document.createElement("span");
  suffix.className = "suffix";
  suffix.textContent = `-${parts.pop()}`;
  $("slug").replaceChildren(document.createTextNode(parts.join("-")), suffix);
  $("site-url").href = result.url;
  $("site-url").textContent = result.url;
  const end = new Date(result.expires_at);
  const remaining = Math.max(0, end - Date.now());
  const hours = Math.ceil(remaining / 3600000);
  $("expiry").textContent = `Fades in ${hours} ${hours === 1 ? "hour" : "hours"} — ${end.toLocaleString()}`;
  const lit = document.querySelector(".moon .lit");
  lit.setAttribute("r", "8"); // fresh uploads start with a full lifetime moon
  $("copy").textContent = "Copy";
  show("success");
}

$("choose-zip").onclick = () => $("zip-input").click();
$("choose-folder").onclick = () => $("folder-input").click();
$("zip-input").onchange = (event) => { choose(visibleFiles([...event.target.files].map((file) => ({ file, path: file.name })))); event.target.value = ""; };
$("folder-input").onchange = (event) => { choose(visibleFiles([...event.target.files].map((file) => ({ file, path: file.webkitRelativePath || file.name })))); event.target.value = ""; };
$("dropzone").addEventListener("dragenter", (event) => { event.preventDefault(); dragDepth++; $("dropzone").classList.add("dragover"); });
$("dropzone").addEventListener("dragover", (event) => event.preventDefault());
$("dropzone").addEventListener("dragleave", (event) => { event.preventDefault(); if (--dragDepth <= 0) { dragDepth = 0; $("dropzone").classList.remove("dragover"); } });
$("dropzone").addEventListener("drop", async (event) => {
  event.preventDefault();
  dragDepth = 0;
  $("dropzone").classList.remove("dragover");
  try {
    const items = [...event.dataTransfer.items].filter((item) => item.kind === "file");
    const entries = items.map((item) => item.webkitGetAsEntry?.()).filter(Boolean);
    const files = entries.length
      ? (await Promise.all(entries.map((entry) => walk(entry)))).flat()
      : [...event.dataTransfer.files].map((file) => ({ file, path: file.name }));
    choose(visibleFiles(files));
  } catch {
    $("error").textContent = "Could not read that folder. Try choosing it with the folder button.";
    show("failed");
  }
});
$("cancel").onclick = () => { cancelled = true; const pending = controller; controller = null; pending?.abort(); activeXHR?.abort(); show("ready"); };
$("retry").onclick = start;
$("choose-another").onclick = () => { selection = null; show("ready"); $("zip-input").click(); };
$("again").onclick = () => { selection = null; show("ready"); };
$("copy").onclick = async () => {
  const url = $("site-url").href;
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(url);
    } else {
      const field = document.createElement("textarea");
      field.value = url;
      field.style.position = "fixed";
      field.style.opacity = "0";
      document.body.append(field);
      field.select();
      const copied = document.execCommand("copy");
      field.remove();
      if (!copied) throw new Error("Copy unavailable");
    }
    $("copy").textContent = "Copied ✓";
  } catch { $("copy").textContent = "Select URL to copy"; $("site-url").focus(); }
};
