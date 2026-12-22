"use strict";

const POLL_MS = 3000;
const CLOCK_MS = 30000;
const MINUTE_MS = 60000;
const FLASH_PARAM = "msg";

const absolute = new Intl.DateTimeFormat("en-GB", { dateStyle: "medium", timeStyle: "short" });

function relative(ms) {
  const minutes = Math.round(Math.abs(ms) / MINUTE_MS);
  if (minutes === 0) return "now";
  const days = Math.floor(minutes / 1440);
  const hours = Math.floor((minutes % 1440) / 60);
  const parts = [[days, "d"], [hours, "h"], [days ? 0 : minutes % 60, "min"]];
  const span = parts.filter(([n]) => n > 0).map(([n, unit]) => `${n} ${unit}`).join(" ");
  return ms > 0 ? `in ${span}` : `${span} ago`;
}

function showTimes() {
  for (const el of document.querySelectorAll("time")) {
    const at = new Date(el.dateTime);
    const text = absolute.format(at);
    el.textContent = "relative" in el.dataset ? `${relative(at - Date.now())} (${text})` : text;
  }
}

// The server's markup per region, from before showTimes changed it: a region is replaced only
// when the server's version changed, so focus and selection survive most polls.
const rendered = new Map();

function remember() {
  for (const el of document.querySelectorAll("[data-live]")) rendered.set(el.dataset.live, el.innerHTML);
}

function update(fresh) {
  for (const next of fresh.querySelectorAll("[data-live]")) {
    const key = next.dataset.live;
    const current = document.querySelector(`[data-live="${key}"]`);
    if (!current || rendered.get(key) === next.innerHTML) continue;
    rendered.set(key, next.innerHTML);
    const open = [...current.querySelectorAll("details[open][id]")].map((el) => el.id);
    current.replaceChildren(...next.childNodes);
    for (const id of open) document.getElementById(id)?.setAttribute("open", "");
  }
  showTimes();
}

async function poll() {
  let pending = true;
  try {
    const response = await fetch(`/${location.search}`);
    if (response.ok) {
      const fresh = new DOMParser().parseFromString(await response.text(), "text/html");
      pending = "pending" in fresh.body.dataset;
      update(fresh);
    }
  } catch {
    // The service can be restarting; the next poll tries again.
  }
  if (pending) setTimeout(poll, POLL_MS);
}

// Without this, a reload would show the message of an old action again.
const url = new URL(location.href);
if (url.searchParams.has(FLASH_PARAM)) {
  url.searchParams.delete(FLASH_PARAM);
  history.replaceState(null, "", url);
}

remember();
showTimes();
setInterval(showTimes, CLOCK_MS);
if ("pending" in document.body.dataset) setTimeout(poll, POLL_MS);
