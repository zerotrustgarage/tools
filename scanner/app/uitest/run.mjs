// UI test for the desktop frontend, run in headless Chromium against the
// binding mock (mock.js). Usage: node uitest/run.mjs [screenshot-dir]
// Requires the playwright package (npm i -g playwright) and a Chromium.
import { createRequire } from "node:module";
import { createServer } from "node:http";
import { readFile } from "node:fs/promises";
import { extname, join, normalize } from "node:path";
import { fileURLToPath } from "node:url";
import assert from "node:assert/strict";

// createRequire honors NODE_PATH, so a global playwright install works.
const { chromium } = createRequire(import.meta.url)("playwright");
const here = fileURLToPath(new URL(".", import.meta.url));
const root = join(here, "..", "frontend");
const shots = process.argv[2];
const types = { ".html": "text/html", ".css": "text/css", ".js": "text/javascript", ".png": "image/png" };

const server = createServer(async (req, res) => {
  const path = normalize(new URL(req.url, "http://x").pathname).replace(/^(\.\.[/\\])+/, "");
  try {
    const body = await readFile(join(root, path === "/" ? "index.html" : path));
    res.writeHead(200, { "content-type": types[extname(path)] || "text/html" });
    res.end(body);
  } catch {
    res.writeHead(404).end(); // /wails/*.js: the mock stands in for them
  }
}).listen(0, "127.0.0.1");
await new Promise((r) => server.once("listening", r));
const url = `http://127.0.0.1:${server.address().port}/`;

const browser = await chromium.launch(process.env.CHROMIUM ? { executablePath: process.env.CHROMIUM } : {});
let failed = false;

async function gentleTests(scheme) {
  const page = await browser.newPage({ viewport: { width: 1320, height: 820 }, colorScheme: scheme });
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.addInitScript({ path: join(here, "mock.js") });
  await page.goto(url);
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  await page.click("#settings-btn");
  assert.equal(await page.isHidden("#gentle-info"), true, "gentle info hidden in default mode");
  assert.equal(await page.isDisabled("#concurrency"), false);
  // SNMP checked in default mode must not leak into a gentle request.
  await page.check("#snmp-on");
  await page.check("#mode-gentle");
  await page.waitForSelector("#gentle-info:not([hidden])");
  const summary = await page.textContent("#gentle-summary");
  for (const want of ["4 hosts at a time", "2 connections per host", "10 probe starts per second", "1500 ms", "22, 80, 443, 445, 515, 631, 8080, 9100", "WS-Discovery, LLMNR, SMB, favicon"]) {
    assert.ok(summary.includes(want), "gentle summary missing " + want + ": " + summary);
  }
  const tradeoff = await page.textContent("#gentle-tradeoff");
  assert.ok(tradeoff.includes("does not remove it") && !/harmless/i.test(tradeoff), tradeoff);
  for (const id of ["#ports", "#concurrency", "#timeout", "#snmp-on", "#snmp-user"]) {
    assert.equal(await page.isDisabled(id), true, id + " must be disabled in gentle mode");
  }
  for (const key of ["banners", "netbios", "mdns", "ssdp", "wsd", "llmnr", "smb", "favicon", "snmp", "ipv6_ping"]) {
    assert.equal(await page.isChecked(`[data-probe="${key}"]`), false, key + " shown on in gentle mode");
  }
  // Gentle mode reads the neighbor table the system already has; it never sends the multicast echo.
  assert.equal(await page.isChecked('[data-probe="ipv6"]'), true, "IPv6 neighbor table stays on in gentle mode");
  assert.ok(summary.includes("IPv6 multicast echo"), "gentle summary must name the skipped echo: " + summary);
  assert.equal(await page.isChecked('[data-probe="ports"]'), true);
  assert.equal(await page.isVisible("#gentle-info"), true);
  if (shots) await page.screenshot({ path: join(shots, `gentle-${scheme}.png`) });
  await page.click("#settings-close");
  await page.click("#scan-btn");
  await page.waitForFunction(() => window.__calls.some((c) => c[0] === "StartScan"));
  const req = (await page.evaluate(() => window.__calls)).find((c) => c[0] === "StartScan")[1];
  assert.equal(req.mode, "gentle");
  assert.equal(req.ports, "");
  assert.equal(req.concurrency, 0);
  assert.equal(req.timeout_ms, 0);
  assert.equal(req.probes.snmp, false);
  assert.equal(req.snmp, null);
  assert.deepEqual(req.probes, { ports: true, banners: false, reverse_dns: true, netbios: false, mdns: false, ssdp: false, wsd: false, llmnr: false, smb: false, favicon: false, snmp: false, ipv6: true, ipv6_ping: false });
  // Back to default restores the user's own probe choices and fields.
  await page.click("#settings-btn");
  await page.check("#mode-default");
  assert.equal(await page.isDisabled("#concurrency"), false);
  assert.equal(await page.isChecked('[data-probe="banners"]'), true, "default probe choices restored");
  assert.equal(await page.isHidden("#gentle-info"), true);
  assert.deepEqual(errors, [], "page errors");
  await page.close();
}

// SC11: the four new probe toggles, settings saved before they existed, and device-reported
// WS-Discovery, LLMNR, SMB2 and favicon text shown only as text.
async function identificationTests(scheme) {
  const page = await browser.newPage({ viewport: { width: 1320, height: 820 }, colorScheme: scheme });
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.addInitScript({ path: join(here, "mock.js") });
  // Settings saved by an earlier version: no entries for the new probes, mDNS switched off by the user.
  await page.addInitScript(() => {
    if (!localStorage.getItem("ztg-scanner:settings")) {
      localStorage.setItem("ztg-scanner:settings", JSON.stringify({ ports: "22,80", concurrency: 64, timeout_ms: 800, mode: "default",
        probes: { ports: true, banners: true, reverse_dns: true, netbios: true, mdns: false, ssdp: true, snmp: false } }));
    }
  });
  await page.goto(url);
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  await page.click("#settings-btn");
  for (const key of ["wsd", "llmnr", "smb", "favicon"]) {
    assert.equal(await page.locator(`[data-probe="${key}"]`).count(), 1, key + " toggle missing");
    assert.equal(await page.isChecked(`[data-probe="${key}"]`), true, key + " should take the default for old saved settings");
  }
  assert.equal(await page.isChecked('[data-probe="mdns"]'), false, "a probe the user switched off stays off");
  for (const key of ["ipv6", "ipv6_ping"]) {
    assert.equal(await page.locator(`[data-probe="${key}"]`).count(), 1, key + " toggle missing");
    assert.equal(await page.isChecked(`[data-probe="${key}"]`), true, key + " should take the default for old saved settings");
  }
  await page.uncheck('[data-probe="smb"]');
  await page.uncheck('[data-probe="wsd"]');
  await page.click("#settings-close");
  await page.click("#scan-btn");
  await page.waitForSelector("#rows tr:nth-child(5)");
  const req = (await page.evaluate(() => window.__calls)).find((c) => c[0] === "StartScan")[1];
  assert.equal(req.mode, "default");
  assert.deepEqual([req.probes.wsd, req.probes.llmnr, req.probes.smb, req.probes.favicon], [false, true, false, true]);

  // Device-reported WS-Discovery text (with markup in it) is text, never markup.
  await page.click('#rows tr[data-ip="192.168.50.40"]');
  await page.waitForSelector("#detail:not([hidden])");
  const camera = await page.textContent("#detail");
  assert.ok(camera.includes("WS-Discovery (device-reported)") && camera.includes("NetworkVideoTransmitter"), camera);
  assert.ok(camera.includes('<img src=x onerror="window.__pwned=1">Cam') && camera.includes("DS-2CD<b>1</b>"), "markup shown as text");
  assert.ok(camera.includes("Announced addresses (not contacted)"));
  assert.equal(await page.locator("#detail img, #detail b").count(), 0);
  assert.equal(await page.locator('#detail a[href^="http://192.168.50.40"]').count(), 0, "an announced address must not become a link");
  assert.equal(await page.evaluate(() => window.__pwned), undefined);

  await page.click('#rows tr[data-ip="192.168.50.20"]');
  const pc = await page.textContent("#detail");
  for (const want of ["LLMNR", "frontdesk-pc", "SMB2 negotiate (server-reported)", "3.0.2", "enabled, not required", "2026-10-29T12:00:00Z", "inferred"]) {
    assert.ok(pc.includes(want), "SMB or LLMNR detail missing " + want);
  }
  await page.click('#rows tr[data-ip="192.168.50.77"]');
  const printer = await page.textContent("#detail");
  assert.ok(printer.includes("33d499a752b8bfaddefd2358485f5e2014da2570d1e5f8b2e94b5cd87c0b6cb8") && printer.includes("-1338840234"), "favicon hashes missing");

  // Optional columns exist, start hidden, and export as plain text.
  await page.click("#columns-btn");
  for (const col of ["llmnr", "wsd", "smb"]) {
    assert.equal(await page.locator(`#columns-menu input[data-col="${col}"]`).count(), 1, col + " column missing");
    assert.equal(await page.isChecked(`#columns-menu input[data-col="${col}"]`), false, col + " column should start hidden");
  }
  await page.check('#columns-menu input[data-col="smb"]');
  assert.match(await page.textContent('#rows tr[data-ip="192.168.50.20"]'), /3\.0\.2/);
  assert.deepEqual(errors, [], "page errors");
  await page.close();
}

// SC3: IPv6 addresses seen in the neighbor table, and devices found only over IPv6. Device text
// stays text, the grid sorts IPv4 before IPv6, and connection actions are offered for IPv4 only.
async function ipv6Tests(scheme) {
  const page = await browser.newPage({ viewport: { width: 1320, height: 820 }, colorScheme: scheme });
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.addInitScript(() => {
    window.__extraHosts = [
      { ip: "192.168.50.90", status: "up", name: "dual-stack", type: "Linux server", mac: "00:1b:21:aa:bb:90", vendor: "Intel Corporate", evidence: ["icmp", "arp"], ipv6: ["fe80::5a%Ethernet", "fd00::5a", "2001:db8:1::5a"], services: [{ port: 22, name: "ssh" }] },
      { ip: "fe80::2a%Ethernet", status: "up", name: '<img src=x onerror="window.__pwned=1">lock', type: "Unknown device", type_reason: "no identifying evidence", mac: "02:aa:bb:cc:dd:01", mac_randomized: true, evidence: ["ndp", "icmp6"], ipv6: ["fe80::2a%Ethernet", "fd00::2a"], services: [{ port: 22, name: "ssh" }, { port: 80, name: "http", http: { status: 200, title: "Lock" } }] },
      { ip: "fd00::7", status: "up", name: "ula-only", type: "Unknown device", mac: "02:aa:bb:cc:dd:02", evidence: ["ndp"], ipv6: ["fd00::7"] },
    ];
  });
  await page.addInitScript({ path: join(here, "mock.js") });
  await page.goto(url);
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  await page.click("#settings-btn");
  for (const key of ["ipv6", "ipv6_ping"]) {
    assert.equal(await page.isChecked(`[data-probe="${key}"]`), true, key + " is on by default");
  }
  await page.click("#settings-close");
  await page.click("#scan-btn");
  await page.waitForSelector("#rows tr:nth-child(8)");
  await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));
  const req = (await page.evaluate(() => window.__calls)).find((c) => c[0] === "StartScan")[1];
  assert.equal(req.probes.ipv6, true);
  assert.equal(req.probes.ipv6_ping, true);

  // Sorted by IP address (the default): every IPv4 address first, then IPv6 in numeric order.
  const order = async () => page.evaluate(() => [...document.querySelectorAll("#rows tr")].map((tr) => tr.dataset.ip));
  let ips = await order();
  const asc = ips.filter((ip) => !ip.includes(":"));
  assert.equal(ips.slice(0, asc.length).join(), asc.join(), "IPv4 addresses first: " + ips);
  assert.deepEqual(ips.slice(asc.length), ["fd00::7", "fe80::2a%Ethernet"], "IPv6 in numeric order: " + ips);
  assert.deepEqual(asc, [...asc].sort((a, b) => a.split(".").reduce((x, o) => x * 256 + Number(o), 0) - b.split(".").reduce((x, o) => x * 256 + Number(o), 0)));

  await page.click('#grid th[data-col="ip"]'); // the other direction reverses it exactly
  assert.deepEqual(await order(), [...ips].reverse());
  await page.click('#grid th[data-col="ip"]');
  assert.deepEqual(await order(), ips);

  // An IPv6-only device: its name is text, the other addresses are listed, actions are IPv4 only.
  await page.click('#rows tr[data-ip="fe80::2a%Ethernet"]');
  await page.waitForSelector("#detail:not([hidden])");
  const lock = await page.textContent("#detail");
  assert.ok(lock.includes('<img src=x onerror="window.__pwned=1">lock'), "markup must show as text");
  assert.ok(lock.includes("fe80::2a%Ethernet") && lock.includes("fd00::2a") && lock.includes("ndp, icmp6"), lock);
  assert.equal(await page.locator("#detail img").count(), 0);
  assert.equal(await page.evaluate(() => window.__pwned), undefined);
  for (const action of ["ping", "traceroute", "ssh", "rdp", "wake", "open-with"]) {
    assert.equal(await page.isDisabled(`#detail [data-action="${action}"]`), true, action + " must be off for an IPv6-only device");
  }
  assert.equal(await page.locator('#detail button:has-text("Open in browser")').count(), 0, "a zoned address cannot be opened in a browser");
  assert.equal(await page.locator("#detail [data-ipv6]").count(), 1, "the other IPv6 address is listed, the primary once");

  // A dual-stack IPv4 device keeps its actions and lists its IPv6 addresses.
  await page.click('#rows tr[data-ip="192.168.50.90"]');
  assert.equal(await page.isDisabled('#detail [data-action="ssh"]'), false);
  assert.equal(await page.locator("#detail [data-ipv6]").count(), 3);
  assert.ok((await page.textContent("#detail")).includes("2001:db8:1::5a"));
  assert.equal(await page.locator("#detail").getAttribute("hidden"), null);

  // The optional column and the search cover IPv6 addresses.
  await page.click("#columns-btn");
  assert.equal(await page.isChecked('#columns-menu input[data-col="ipv6"]'), false, "the IPv6 column starts hidden");
  await page.check('#columns-menu input[data-col="ipv6"]');
  assert.match(await page.textContent('#rows tr[data-ip="192.168.50.90"] td[data-col="ipv6"]'), /fe80::5a%Ethernet fd00::5a 2001:db8:1::5a/);
  await page.keyboard.press("Escape");
  await page.fill("#filter", "2001:db8:1::5a");
  await page.waitForFunction(() => document.querySelectorAll("#rows tr").length === 1);
  assert.equal((await order()).join(), "192.168.50.90");
  assert.deepEqual(errors, [], "page errors");
  await page.close();
}

async function targetSetTests(scheme) {
  const page = await browser.newPage({ viewport: { width: 1320, height: 820 }, colorScheme: scheme });
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.addInitScript({ path: join(here, "mock.js") });
  await page.goto(url);
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  await page.click("#settings-btn");
  await page.check("#snmp-on");
  await page.fill("#snmp-user", "saved-target-test-user");
  await page.fill("#snmp-auth-pass", "saved-target-auth-secret");
  await page.fill("#snmp-priv-pass", "saved-target-priv-secret");
  await page.click("#settings-close");
  await page.click("#target-sets-btn");
  await page.waitForSelector("#target-sets:not([hidden])");

  const unsafeSite = '<img src=x onerror="window.__pwned=1">';
  const unsafeName = '<svg onload="window.__pwned=2">';
  await page.fill("#target-set-site", unsafeSite);
  await page.fill("#target-set-name", unsafeName);
  await page.fill("#target-set-targets", "192.168.60.0/24 # office\n192.168.60.1, printer.lan");
  await page.click("#target-set-save");
  await page.waitForFunction(() => JSON.parse(localStorage.getItem("ztg-scanner:target-sets") || "{}").sets?.length === 1);
  let stored = await page.evaluate(() => JSON.parse(localStorage.getItem("ztg-scanner:target-sets")));
  assert.deepEqual(Object.keys(stored).sort(), ["sets", "version"]);
  assert.equal(stored.version, 1);
  assert.deepEqual(stored.sets[0], { site: unsafeSite, name: unsafeName, targets: "192.168.60.0/24, 192.168.60.1, printer.lan" });
  assert.ok(!JSON.stringify(stored).includes("secret"), "saved target sets must exclude SNMP credentials");
  assert.ok(!JSON.stringify(stored).includes("passphrase"));
  assert.equal((await page.evaluate(() => window.__calls)).filter(c => ["StartScan", "DeviceAction", "OpenWeb"].includes(c[0])).length, 0,
    "saving a target set must not scan, probe or authorize a public target");
  assert.equal(await page.locator("#target-set-list option").count(), 1);
  assert.equal(await page.locator("#target-sets img, #target-sets svg").count(), 0, "saved labels must be inserted as text");
  assert.equal(await page.evaluate(() => window.__pwned), undefined);

  // Reload proves local persistence. Selecting a set fills an editable draft.
  await page.reload();
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  await page.click("#target-sets-btn");
  await page.selectOption("#target-set-list", { index: 0 });
  assert.equal(await page.inputValue("#target-set-site"), unsafeSite);
  assert.equal(await page.inputValue("#target-set-name"), unsafeName);
  assert.equal(await page.inputValue("#target-set-targets"), stored.sets[0].targets);

  // An import is a draft edit only. Cancellation and errors preserve it.
  const draftBeforeImport = await page.inputValue("#target-set-targets");
  await page.evaluate(() => { window.__targetImport = { result: "" }; });
  await page.click("#target-set-import");
  assert.equal(await page.inputValue("#target-set-targets"), draftBeforeImport);
  await page.evaluate(() => { window.__targetImport = { error: "fixture import failure" }; });
  await page.click("#target-set-import");
  assert.equal(await page.inputValue("#target-set-targets"), draftBeforeImport);
  assert.equal((await page.evaluate(() => window.__calls)).filter(c => ["StartScan", "DeviceAction"].includes(c[0])).length, 0);
  await page.evaluate(() => { window.__targetImport = { result: "10.20.0.0/16\n10.20.0.0/16" }; });
  await page.click("#target-set-import");
  await page.waitForFunction(() => document.getElementById("target-set-targets").value === "10.20.0.0/16");

  // Saving the same site/name asks before replacing the existing entry.
  await page.fill("#target-set-targets", "10.20.1.0/24");
  await page.click("#target-set-save");
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-cancel");
  stored = await page.evaluate(() => JSON.parse(localStorage.getItem("ztg-scanner:target-sets")));
  assert.equal(stored.sets.length, 1);
  assert.equal(stored.sets[0].targets, "192.168.60.0/24, 192.168.60.1, printer.lan");
  await page.click("#target-set-save");
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-ok");
  await page.waitForFunction(() => JSON.parse(localStorage.getItem("ztg-scanner:target-sets") || "{}").sets?.[0]?.targets === "10.20.1.0/24");

  // Add a second client set, then apply the public target draft. Applying only
  // changes the active client and target field; Scan still asks authorization.
  await page.fill("#target-set-site", "Other client");
  await page.fill("#target-set-name", "Public test");
  await page.fill("#target-set-targets", "8.8.8.8");
  await page.click("#target-set-save");
  await page.waitForFunction(() => JSON.parse(localStorage.getItem("ztg-scanner:target-sets") || "{}").sets?.length === 2);
  if (shots) {
    await page.screenshot({ path: join(shots, `target-sets-${scheme}.png`) });
    await page.setViewportSize({ width: 960, height: 640 });
    await page.screenshot({ path: join(shots, `target-sets-${scheme}-960.png`) });
    await page.setViewportSize({ width: 1320, height: 820 });
  }
  await page.selectOption("#target-set-list", { index: 1 });
  await page.click("#target-set-load");
  await page.waitForFunction(() => document.getElementById("targets").value === "8.8.8.8");
  assert.equal(await page.inputValue("#site"), "Other client");
  let calls = await page.evaluate(() => window.__calls);
  assert.ok(calls.some(c => c[0] === "ValidateTargets"));
  assert.ok(calls.some(c => c[0] === "NewSite"));
  assert.ok(calls.some(c => c[0] === "SetSite" && c[1] === "Other client"));
  assert.equal(calls.filter(c => ["StartScan", "DeviceAction", "OpenWeb"].includes(c[0])).length, 0,
    "applying a saved public target must not scan, probe or authorize it");
  await page.click("#scan-btn");
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-cancel");
  assert.equal((await page.evaluate(() => window.__calls)).filter(c => c[0] === "StartScan").some(c => c[1].allow_public), false,
    "the public authorization confirmation must remain explicit at Scan time");

  // Create dirty results, then verify a canceled apply keeps them and their
  // annotations and SNMP draft credentials. Confirmed apply clears them.
  await page.fill("#targets", "192.168.50.0/24");
  await page.evaluate(() => { window.__scanInterval = 250; });
  await page.click("#scan-btn");
  await page.waitForFunction(() => document.getElementById("target-set-save").disabled);
  await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));
  assert.equal(await page.isDisabled("#target-set-save"), false, "saved set controls unlock when scanning ends");
  await page.click('#rows tr[data-ip="192.168.50.20"]');
  await page.fill("#device-notes", "existing client note");
  await page.click("#apply-notes");
  await page.click("#settings-btn");
  await page.check("#snmp-on");
  await page.fill("#snmp-auth-pass", "transient-auth");
  await page.fill("#snmp-priv-pass", "transient-priv");
  await page.click("#settings-close");
  await page.click("#target-sets-btn");
  const newSiteCallsBeforeInvalidDraft = (await page.evaluate(() => window.__calls)).filter(c => c[0] === "NewSite").length;
  await page.fill("#target-set-name", "Invalid label probe");
  await page.locator("#target-set-site").evaluate((el) => {
    el.value = "invalid\0client";
    el.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await page.click("#target-set-load");
  await page.waitForFunction(() => document.getElementById("target-set-status").textContent.includes("without control characters"));
  assert.equal((await page.evaluate(() => window.__calls)).filter(c => c[0] === "NewSite").length, newSiteCallsBeforeInvalidDraft,
    "invalid site labels must be rejected before clearing current results");
  assert.equal(await page.locator('#rows tr[data-ip="192.168.50.20"]').count(), 1);
  await page.click("#target-set-list");
  await page.selectOption("#target-set-list", { index: 1 });
  await page.evaluate(() => { window.__holdTargetValidation = true; });
  await page.click("#target-set-load");
  await page.waitForFunction(() => window.__releaseTargetValidation);
  assert.equal(await page.isDisabled("#scan-btn"), true, "Scan stays disabled while target validation is pending");
  await page.evaluate(() => { window.__holdTargetValidation = false; window.__releaseTargetValidation(); });
  await page.waitForSelector("#modal:not([hidden])");
  assert.equal(await page.isDisabled("#scan-btn"), true, "Scan stays disabled while dirty-result confirmation is pending");
  await page.click("#modal-cancel");
  await page.waitForFunction(() => !document.getElementById("scan-btn").disabled);
  assert.equal(await page.inputValue("#targets"), "192.168.50.0/24");
  assert.equal(await page.locator('#rows tr[data-ip="192.168.50.20"]').count(), 1);
  assert.equal(await page.inputValue("#snmp-auth-pass"), "transient-auth");
  assert.equal(await page.inputValue("#snmp-priv-pass"), "transient-priv");
  await page.selectOption("#target-set-list", { index: 1 });
  await page.evaluate(() => { window.__holdTargetValidation = true; });
  await page.click("#target-set-load");
  await page.waitForFunction(() => window.__releaseTargetValidation);
  await page.evaluate(() => { window.__holdTargetValidation = false; window.__releaseTargetValidation(); });
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-ok");
  await page.waitForFunction(() => document.querySelectorAll("#rows tr").length === 0);
  assert.equal(await page.locator("#device-notes").count(), 0, "applying another client clears the selected inventory detail");
  assert.equal(await page.inputValue("#snmp-auth-pass"), "");
  assert.equal(await page.inputValue("#snmp-priv-pass"), "");
  assert.equal(await page.isChecked("#snmp-on"), false);

  // Delete also requires confirmation, and cancel leaves the stored set.
  await page.click("#target-sets-btn");
  await page.selectOption("#target-set-list", { index: 1 });
  await page.click("#target-set-delete");
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-cancel");
  assert.equal(await page.locator("#target-set-list option").count(), 2);
  await page.click("#target-set-delete");
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-ok");
  await page.waitForFunction(() => JSON.parse(localStorage.getItem("ztg-scanner:target-sets") || "{}").sets?.length === 1);

  // A failed storage write is reported and leaves the stored sets unchanged.
  const beforeFailedWrite = await page.evaluate(() => localStorage.getItem("ztg-scanner:target-sets"));
  await page.fill("#target-set-site", "Storage failure client");
  await page.fill("#target-set-name", "Unavailable");
  await page.fill("#target-set-targets", "192.168.70.0/24");
  await page.evaluate(() => {
    const original = Storage.prototype.setItem;
    window.__originalStorageSetItem = original;
    Storage.prototype.setItem = function (key, value) {
      if (key === "ztg-scanner:target-sets") throw new Error("fixture storage failure");
      return original.call(this, key, value);
    };
  });
  await page.click("#target-set-save");
  await page.waitForFunction(() => document.getElementById("target-set-status").textContent.includes("fixture storage failure"));
  assert.equal(await page.evaluate(() => localStorage.getItem("ztg-scanner:target-sets")), beforeFailedWrite);
  await page.evaluate(() => { Storage.prototype.setItem = window.__originalStorageSetItem; });

  // Malformed persisted data is surfaced without crashing or being rewritten.
  await page.evaluate(() => localStorage.setItem("ztg-scanner:target-sets", '{"version":2,"sets":[]}'));
  await page.reload();
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  await page.click("#target-sets-btn");
  await page.waitForFunction(() => document.getElementById("target-set-status").textContent.includes("malformed format"));
  assert.equal(await page.locator("#target-set-list option").count(), 0);
  assert.equal(await page.isDisabled("#target-set-save"), true);
  assert.equal(await page.evaluate(() => localStorage.getItem("ztg-scanner:target-sets")), '{"version":2,"sets":[]}');
  await page.click("#target-set-reset");
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-cancel");
  assert.equal(await page.evaluate(() => localStorage.getItem("ztg-scanner:target-sets")), '{"version":2,"sets":[]}');
  assert.equal(await page.isVisible("#target-set-reset"), true, "canceling reset keeps recovery available");
  await page.click("#target-set-reset");
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-ok");
  await page.waitForFunction(() => localStorage.getItem("ztg-scanner:target-sets") === null);
  assert.equal(await page.locator("#target-set-list option").count(), 0);
  assert.equal(await page.isVisible("#target-set-reset"), false);
  assert.deepEqual(errors, [], "target set page errors");
  await page.close();
}

async function scheduleTests(scheme) {
  const page = await browser.newPage({ viewport: { width: 1320, height: 820 }, colorScheme: scheme });
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  page.on("console", (m) => m.type() === "error" && /Content Security Policy/i.test(m.text()) && errors.push(m.text()));
  await page.addInitScript({ path: join(here, "mock.js") });
  await page.goto(url);
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  const calls = () => page.evaluate(() => window.__calls);
  const schedules = () => page.evaluate(() => JSON.parse(localStorage.getItem("ztg-scanner:schedules") || "null"));
  const lastSet = async () => (await calls()).filter((c) => c[0] === "SetSchedules").at(-1)[1];
  const saveSet = async (site, name, targets) => {
    await page.fill("#target-set-site", site);
    await page.fill("#target-set-name", name);
    await page.fill("#target-set-targets", targets);
    await page.click("#target-set-save");
    await page.waitForFunction((n) => document.getElementById("target-set-status").textContent.includes("saved") && [...document.querySelectorAll("#target-set-list option")].some((o) => o.textContent.endsWith(n)), name);
  };
  const select = async (name) => {
    const value = await page.evaluate((n) => [...document.querySelectorAll("#target-set-list option")].find((o) => o.textContent.endsWith(n)).value, name);
    await page.selectOption("#target-set-list", value);
  };

  // Off by default: nothing is stored or sent until the technician turns a schedule on.
  assert.equal(await schedules(), null);
  assert.deepEqual(await lastSet(), []);
  assert.equal(await page.isHidden("#schedule-state"), true);
  await page.click("#target-sets-btn");
  await page.waitForSelector("#target-sets:not([hidden])");
  assert.equal(await page.isDisabled("#schedule-apply"), true, "no saved set selected: nothing to schedule");
  assert.match(await page.textContent("#schedule-status"), /Choose a saved set/);
  const help = await page.textContent("#schedule-help");
  for (const want of ["only while ZTG Scanner is open", "installs no Windows service, scheduled task or startup entry", "never SNMP", "public range is never rescanned automatically"]) {
    assert.ok(help.includes(want), "help text missing: " + want);
  }
  await saveSet("Clinic", "Main LAN", "10.20.0.0/24");
  await saveSet("Other", "Public", "8.8.8.8");
  await saveSet("Lab", "Names", "printer.lan");
  await select("Main LAN");
  assert.equal(await page.isChecked("#schedule-enabled"), false);
  assert.equal(await page.isChecked("#schedule-toast"), false, "the Windows notification writes to the user registry, so it is opt-in");

  // Enable: validated first, stored without targets, and sent to the app with the set's targets.
  await page.check("#schedule-enabled");
  await page.selectOption("#schedule-interval", "15");
  await page.click("#schedule-apply");
  await page.waitForFunction(() => document.getElementById("schedule-status").textContent.startsWith("Schedule saved."));
  let stored = await schedules();
  assert.equal(stored.schedules.length, 1);
  const sched = stored.schedules[0];
  assert.deepEqual([sched.site, sched.name, sched.interval_minutes, sched.desktop_toast, sched.scan.mode, sched.scan.probes.snmp], ["Clinic", "Main LAN", 15, false, "default", false]);
  assert.ok(!("targets" in sched), "targets come from the saved set, not the schedule");
  assert.ok(!JSON.stringify(stored).includes("passphrase") && !JSON.stringify(stored).includes("allow_public"));
  const sent = await lastSet();
  assert.equal(sent.length, 1);
  assert.equal(sent[0].targets, "10.20.0.0/24");
  assert.equal(sent[0].interval_minutes, 15);
  assert.equal(await page.isVisible("#schedule-state"), true);
  assert.match(await page.textContent("#schedule-state"), /Scheduled rescans on: 1/);
  assert.match(await page.textContent("#schedule-status"), /Next rescan at about/);
  assert.match(await page.textContent("#schedule-folder"), /ZTG Scanner/);
  if (shots) await page.screenshot({ path: join(shots, `schedule-${scheme}.png`) });

  // A public range, and a host name, are refused with the reason; nothing is saved or sent.
  const before = (await calls()).filter((c) => c[0] === "SetSchedules").length;
  await select("Public");
  assert.equal(await page.isChecked("#schedule-enabled"), false);
  await page.check("#schedule-enabled");
  await page.click("#schedule-apply");
  await page.waitForFunction(() => document.getElementById("schedule-status").textContent.startsWith("Not scheduled:"));
  const refusal = await page.textContent("#schedule-status");
  assert.match(refusal, /private and link-local addresses only/);
  assert.match(refusal, /fresh authorization/);
  assert.equal(await page.isChecked("#schedule-enabled"), false, "a refused schedule must not look enabled");
  assert.equal((await schedules()).schedules.length, 1);
  assert.equal((await calls()).filter((c) => c[0] === "SetSchedules").length, before, "a refused schedule must not reach the app");
  await select("Names");
  await page.check("#schedule-enabled");
  await page.click("#schedule-apply");
  await page.waitForFunction(() => /host name/.test(document.getElementById("schedule-status").textContent));
  assert.equal((await schedules()).schedules.length, 1);

  // A schedule follows the scan mode chosen in Settings when it is applied: gentle stays gentle, without SNMP.
  await page.click("#target-sets-close");
  await page.click("#settings-btn");
  await page.check("#snmp-on");
  await page.check("#mode-gentle");
  await page.click("#settings-close");
  await page.click("#target-sets-btn");
  await select("Main LAN");
  await page.check("#schedule-enabled");
  await page.click("#schedule-apply");
  await page.waitForFunction(() => document.getElementById("schedule-status").textContent.startsWith("Schedule saved."));
  const gentle = (await schedules()).schedules[0];
  assert.deepEqual([gentle.scan.mode, gentle.scan.ports, gentle.scan.concurrency, gentle.scan.timeout_ms, gentle.scan.probes.snmp], ["gentle", "", 0, 0, false]);
  assert.match(await page.textContent("#schedule-status"), /gentle mode/);
  await page.click("#target-sets-close");
  await page.click("#settings-btn");
  await page.check("#mode-default");
  await page.click("#settings-close");

  // It persists: after a reload the app is given the schedule again, with the set's targets.
  await page.reload();
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  await page.waitForFunction(() => window.__calls.some((c) => c[0] === "SetSchedules" && c[1].length === 1));
  const again = await lastSet();
  assert.deepEqual([again[0].site, again[0].name, again[0].targets, again[0].scan.mode], ["Clinic", "Main LAN", "10.20.0.0/24", "gentle"]);
  await page.waitForSelector("#schedule-state:not([hidden])");

  // The scheduled rescan is running: the status bar says so and the stop button reaches the app.
  await page.evaluate(() => window.__emit("schedule:status", [{ key: "clinic\u0000main lan", site: "Clinic", name: "Main LAN", interval_minutes: 15, running: true, skipped: 0 }]));
  await page.waitForSelector("#schedule-stop:not([hidden])");
  assert.match(await page.textContent("#schedule-state"), /Scheduled rescan running: Clinic · Main LAN/);
  await page.click("#schedule-stop");
  assert.ok((await calls()).some((c) => c[0] === "StopScheduled"));

  // New devices: a banner with counts and addresses (text only), the window title, and a way to see the changes.
  const title = await page.title();
  const hostileSite = '<img src=x onerror="window.__pwned=1">';
  await page.evaluate((site) => window.__emit("schedule:notice", { key: "clinic\u0000main lan", site, name: "Main LAN", new_count: 2, addresses: ["10.20.0.50", "10.20.0.51"], up: 12, at: "2026-10-29T10:00:00Z", title: "ZTG Scanner: 2 new devices", text: "10.20.0.50, 10.20.0.51" }), hostileSite);
  await page.waitForSelector("#schedule-banner:not([hidden])");
  const banner = await page.textContent("#schedule-banner-list");
  assert.ok(banner.includes("2 new devices") && banner.includes("10.20.0.50, 10.20.0.51") && banner.includes("Main LAN"), banner);
  assert.equal(await page.locator("#schedule-banner img").count(), 0, "labels must be inserted as text");
  assert.equal(await page.evaluate(() => window.__pwned), undefined);
  assert.deepEqual((await calls()).filter((c) => c[0] === "WindowSetTitle").at(-1), ["WindowSetTitle", title + ": 2 new devices"]);
  if (shots) await page.screenshot({ path: join(shots, `schedule-banner-${scheme}.png`), clip: { x: 0, y: 0, width: 1320, height: 200 } });
  // A second schedule's notice is listed beside the first, not instead of it.
  await page.evaluate(() => window.__emit("schedule:notice", { key: "lab\u0000floor", site: "Lab", name: "Floor", new_count: 1, addresses: ["10.30.0.9"], up: 4, at: "2026-10-29T10:05:00Z", title: "ZTG Scanner: 1 new device", text: "10.30.0.9" }));
  assert.equal(await page.locator("#schedule-banner-list li").count(), 2);
  assert.deepEqual((await calls()).filter((c) => c[0] === "WindowSetTitle").at(-1), ["WindowSetTitle", title + ": 3 new devices"]);
  await page.click("#schedule-banner-list li:first-child button");
  await page.waitForSelector("#comparison:not([hidden])");
  assert.ok((await calls()).some((c) => c[0] === "ScheduleChanges" && c[1] === "clinic\u0000main lan"));
  assert.match(await page.textContent("#comparison-source"), /^Previous rescan of Clinic/);
  assert.match(await page.textContent("#comparison-list"), /New: 10\.0\.0\.50/);
  assert.equal(await page.locator("#comparison img").count(), 0, "device names must be inserted as text");
  assert.equal(await page.evaluate(() => window.__pwned), undefined);
  await page.click("#comparison-close");
  await page.click("#schedule-banner-dismiss");
  assert.equal(await page.isHidden("#schedule-banner"), true);
  assert.deepEqual((await calls()).filter((c) => c[0] === "WindowSetTitle").at(-1), ["WindowSetTitle", title]);

  // The layout is the same with the banner showing: the grid keeps its height.
  const gridHeight = () => page.evaluate(() => document.querySelector(".workspace").getBoundingClientRect().height);
  const without = await gridHeight();
  await page.evaluate(() => window.__emit("schedule:notice", { key: "k", site: "S", name: "N", new_count: 1, addresses: ["10.0.0.1"], up: 1, at: "", title: "ZTG Scanner: 1 new device", text: "10.0.0.1" }));
  const withBanner = await gridHeight();
  assert.ok(withBanner > 100 && withBanner < without, "the workspace must shrink, not move off screen, when the banner shows");
  await page.click("#schedule-banner-dismiss");

  // Turning it off removes it from storage and from the app.
  await page.click("#target-sets-btn");
  await select("Main LAN");
  assert.equal(await page.isChecked("#schedule-enabled"), true);
  await page.uncheck("#schedule-enabled");
  await page.click("#schedule-apply");
  await page.waitForFunction(() => document.getElementById("schedule-status").textContent.startsWith("Schedule turned off."));
  assert.deepEqual((await schedules()).schedules, []);
  assert.deepEqual(await lastSet(), []);
  assert.equal(await page.isHidden("#schedule-state"), true);

  // Deleting a saved set stops its schedule.
  await page.check("#schedule-enabled");
  await page.click("#schedule-apply");
  await page.waitForFunction(() => document.getElementById("schedule-status").textContent.startsWith("Schedule saved."));
  assert.equal((await lastSet()).length, 1);
  await page.click("#target-set-delete");
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-ok");
  await page.waitForFunction(() => JSON.parse(localStorage.getItem("ztg-scanner:schedules")).schedules.length === 0);
  assert.deepEqual(await lastSet(), []);

  // Malformed stored schedules are not trusted: scheduling is blocked until they are reset.
  await page.evaluate(() => localStorage.setItem("ztg-scanner:schedules", '{"version":1,"schedules":[{"site":"x","name":"y","interval_minutes":1,"desktop_toast":true,"scan":{}}]}'));
  await page.reload();
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  await page.click("#target-sets-btn");
  await page.selectOption("#target-set-list", { index: 0 });
  await page.waitForFunction(() => document.getElementById("schedule-status").textContent.includes("malformed format"));
  assert.equal(await page.isDisabled("#schedule-apply"), true);
  assert.equal(await page.isVisible("#schedule-reset"), true);
  assert.equal((await calls()).filter((c) => c[0] === "SetSchedules").length, 0, "nothing is scheduled from malformed data");
  await page.click("#schedule-reset");
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-ok");
  await page.waitForFunction(() => localStorage.getItem("ztg-scanner:schedules") === null);
  assert.equal(await page.isVisible("#schedule-reset"), false);
  assert.equal(await page.isDisabled("#schedule-apply"), false);

  assert.deepEqual(errors, [], "schedule page errors");
  await page.close();
}

async function openWithTests(scheme) {
  const page = await browser.newPage({ viewport: { width: 1320, height: 820 }, colorScheme: scheme });
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  page.on("console", (m) => m.type() === "error" && /Content Security Policy/i.test(m.text()) && errors.push(m.text()));
  await page.addInitScript({ path: join(here, "mock.js") });
  await page.goto(url);
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  const calls = () => page.evaluate(() => window.__calls);
  const stored = () => page.evaluate(() => JSON.parse(localStorage.getItem("ztg-scanner:open-with")));
  await page.click("#scan-btn");
  await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));

  // No commands yet: the menu says so and offers the editor.
  await page.click('#rows tr[data-ip="192.168.50.20"]');
  await page.click('#detail button[data-action="open-with"]');
  await page.waitForSelector("#openwith-menu:not([hidden]) #openwith-manage");
  assert.match(await page.textContent("#openwith-menu"), /No commands yet/);
  await page.click("#openwith-manage");
  await page.waitForSelector("#open-with:not([hidden])");

  // Add a program command; the preview shows the exact argument vector, one argument per line.
  await page.fill("#ow-name", "PuTTY");
  await page.fill("#ow-program", "C:\\Program Files\\PuTTY\\putty.exe");
  await page.fill("#ow-args", "-ssh\nadmin@{hostname}\n");
  await page.fill("#ow-test-host", "srv-01.lab.lan");
  await page.click("#ow-preview-btn");
  await page.waitForFunction(() => document.getElementById("ow-preview").textContent.includes("srv-01.lab.lan"));
  const preview = await page.textContent("#ow-preview");
  assert.match(preview, /program {2}\[C:\\Program Files\\PuTTY\\putty.exe\]/);
  assert.match(preview, /arg 1 {4}\[-ssh\]/);
  assert.match(preview, /arg 2 {4}\[admin@srv-01.lab.lan\]/);
  assert.equal((await calls()).filter((c) => c[0] === "OpenWith").length, 0, "preview must not launch");
  await page.fill("#ow-test-host", "-oProxyCommand=calc");
  await page.click("#ow-preview-btn");
  await page.waitForFunction(() => document.getElementById("ow-preview").textContent.startsWith("Not usable"));
  await page.fill("#ow-test-host", "srv-01.lab.lan");
  await page.click("#ow-save");
  await page.waitForFunction(() => JSON.parse(localStorage.getItem("ztg-scanner:open-with") || "{}").commands?.length === 1);
  assert.deepEqual(await stored(), { version: 1, commands: [{ name: "PuTTY", kind: "program", program: "C:\\Program Files\\PuTTY\\putty.exe", args: ["-ssh", "admin@{hostname}"] }] });

  // A URL command, and a refused shell, which saves nothing.
  await page.click("#ow-new");
  await page.fill("#ow-name", "RMM console");
  await page.selectOption("#ow-kind", "url");
  assert.equal(await page.isVisible("#ow-program"), false);
  await page.fill("#ow-url", "https://rmm.example.com/console?ip={ip}&name={hostname}");
  await page.click("#ow-save");
  await page.waitForFunction(() => JSON.parse(localStorage.getItem("ztg-scanner:open-with") || "{}").commands?.length === 2);
  await page.click("#ow-new");
  await page.fill("#ow-name", "Shell");
  await page.fill("#ow-program", "C:\\Windows\\System32\\cmd.exe");
  await page.fill("#ow-args", "/c\n{ip}");
  await page.click("#ow-save");
  await page.waitForFunction(() => /shell or script host/.test(document.getElementById("ow-status").textContent));
  assert.equal((await stored()).commands.length, 2, "a refused command must not be stored");
  assert.equal(await page.locator("#ow-list option").count(), 2);

  // Edit: selecting fills the form; saving under the same name replaces in place.
  await page.selectOption("#ow-list", { index: 0 });
  assert.equal(await page.inputValue("#ow-name"), "PuTTY");
  assert.equal(await page.inputValue("#ow-args"), "-ssh\nadmin@{hostname}");
  await page.fill("#ow-args", "-ssh\n-P\n22\nadmin@{hostname}");
  await page.click("#ow-save");
  await page.waitForFunction(() => JSON.parse(localStorage.getItem("ztg-scanner:open-with")).commands[0].args.length === 4);
  assert.equal((await stored()).commands.length, 2);
  await page.click("#open-with-close");

  // Survives a reload and is handed to the app again before any menu is built.
  await page.reload();
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  await page.click("#scan-btn");
  await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));

  // The row menu, from the Open with button and from a right click. A name that is a valid DNS name enables
  // both commands; a device with no name has the hostname commands disabled with the reason, and still lists them.
  await page.click('#rows tr[data-ip="192.168.50.20"]');
  await page.click('#detail button[data-action="open-with"]');
  await page.waitForSelector('#openwith-menu button[data-command="PuTTY"]');
  assert.equal(await page.isDisabled('#openwith-menu button[data-command="PuTTY"]'), false);
  if (shots) await page.screenshot({ path: join(shots, `open-with-menu-${scheme}.png`) });
  await page.click('#openwith-menu button[data-command="PuTTY"]');
  await page.waitForFunction(() => window.__calls.some((c) => c[0] === "OpenWith"));
  assert.deepEqual((await calls()).filter((c) => c[0] === "OpenWith").at(-1), ["OpenWith", "PuTTY", "192.168.50.20", false]);
  assert.equal(await page.isHidden("#openwith-menu"), true, "menu closes after a choice");
  await page.waitForFunction(() => document.getElementById("toast").textContent === "Opened PuTTY for 192.168.50.20");

  await page.click('#rows tr[data-ip="192.168.50.120"]', { button: "right" });
  await page.waitForSelector('#openwith-menu button[data-command="PuTTY"]');
  assert.equal(await page.isDisabled('#openwith-menu button[data-command="PuTTY"]'), true);
  assert.match(await page.textContent('#openwith-menu button[data-command="PuTTY"]'), /not a valid DNS name/);
  assert.equal(await page.isDisabled('#openwith-menu button[data-command="RMM console"]'), true);
  assert.equal(await page.evaluate(() => document.querySelector('#rows tr.selected')?.dataset.ip), "192.168.50.120");
  const before = (await calls()).filter((c) => c[0] === "OpenWith").length;
  await page.click('#openwith-menu button[data-command="PuTTY"]', { force: true, timeout: 1000 }).catch(() => {});
  assert.equal((await calls()).filter((c) => c[0] === "OpenWith").length, before, "an unavailable command must not launch");
  await page.keyboard.press("Escape");
  assert.equal(await page.isHidden("#openwith-menu"), true);

  // Device-reported text is only ever text, even in the menu's reasons and the toast.
  assert.equal(await page.locator("#openwith-menu img").count(), 0);
  assert.equal(await page.evaluate(() => window.__pwned), undefined);

  // Delete needs a confirmation.
  await page.click("#settings-btn");
  await page.click("#open-with-edit");
  await page.selectOption("#ow-list", { index: 1 });
  await page.click("#ow-delete");
  await page.waitForSelector("#modal:not([hidden])");
  await page.click("#modal-cancel");
  assert.equal((await stored()).commands.length, 2);
  await page.click("#ow-delete");
  await page.click("#modal-ok");
  await page.waitForFunction(() => JSON.parse(localStorage.getItem("ztg-scanner:open-with")).commands.length === 1);
  if (shots) await page.screenshot({ path: join(shots, `open-with-editor-${scheme}.png`) });

  // Stored data that the app refuses leaves no command active and offers a reset; nothing is silently dropped.
  await page.evaluate(() => localStorage.setItem("ztg-scanner:open-with", JSON.stringify({ version: 1, commands: [{ name: "Shell", kind: "program", program: "C:\\Windows\\System32\\cmd.exe", args: ["/c"] }] })));
  await page.reload();
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  await page.click("#scan-btn");
  await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));
  await page.click('#rows tr[data-ip="192.168.50.20"]');
  await page.click('#detail button[data-action="open-with"]');
  await page.waitForSelector("#openwith-menu #openwith-manage");
  assert.match(await page.textContent("#openwith-menu"), /could not be loaded/);
  assert.equal(await page.locator("#openwith-menu button[data-command]").count(), 0);
  await page.click("#openwith-manage");
  assert.equal(await page.isVisible("#ow-reset"), true);
  assert.equal(await page.isDisabled("#ow-save"), false);
  await page.click("#ow-reset");
  await page.click("#modal-ok");
  await page.waitForFunction(() => localStorage.getItem("ztg-scanner:open-with") === null);
  assert.equal(await page.isVisible("#ow-reset"), false);

  assert.equal((await calls()).filter((c) => ["StartScan"].includes(c[0])).length >= 1, true);
  assert.deepEqual(errors, [], "open with page errors");
  await page.close();
}

// On Linux the window names Linux paths, clients and power settings, and none of the Windows ones.
async function linuxTests(scheme) {
  const page = await browser.newPage({ viewport: { width: 1320, height: 820 }, colorScheme: scheme });
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.addInitScript({ path: join(here, "mock.js") });
  await page.goto(url + "?platform=linux");
  await page.waitForFunction(() => document.getElementById("targets")?.value === "192.168.50.0/24");
  assert.equal(await page.getAttribute("#ow-program", "placeholder"), "/usr/bin/remmina");
  assert.equal(await page.textContent('label[for="ow-program"]'), "Program (full path to an installed program)");
  const help = await page.textContent("#schedule-help");
  assert.match(help, /power saver mode/);
  assert.doesNotMatch(help, /Windows/);
  const toastLabel = await page.textContent('label:has(#schedule-toast)');
  assert.match(toastLabel, /desktop notification/);
  assert.doesNotMatch(toastLabel, /registry/);
  assert.equal(await page.locator("#schedule-toast").count(), 1, "the checkbox survives the text change");
  assert.deepEqual(errors, [], "linux page errors");
  await page.close();
}

try {
  for (const scheme of ["dark", "light"]) {
    const page = await browser.newPage({ viewport: { width: 1320, height: 820 }, colorScheme: scheme });
    const errors = [];
    page.on("pageerror", (e) => errors.push(String(e)));
    // A Content-Security-Policy violation means the UI silently lost a style or script.
    page.on("console", (m) => m.type() === "error" && /Content Security Policy/i.test(m.text()) && errors.push(m.text()));
    await page.addInitScript({ path: join(here, "mock.js") });
    let updateRequests = 0;
    await page.route("https://api.github.com/repos/zerotrustgarage/tools/releases?*", async route => {
      updateRequests++;
      await route.fulfill({ contentType: "application/json", headers: { "access-control-allow-origin": "*" }, body: JSON.stringify([
        { tag_name: "scanner-v0.5.0", published_at: "2026-10-22T12:00:00Z", draft: false, prerelease: false, html_url: "https://evil.example", assets: [
          { name: "ZTG-Scanner-0.5.0-x64.msi", state: "uploaded", size: 100 },
          { name: "SHA256SUMS.txt", state: "uploaded", size: 100 },
        ] },
      ]) });
    });
    await page.goto(url);

    // Prefilled from the machine's networks.
    await page.waitForFunction(() => document.getElementById("targets").value === "192.168.50.0/24");
    assert.equal(await page.title(), "ZTG Scanner 0.2.0-test");
    assert.equal(await page.textContent("#build-version"), "v0.2.0-test");
    assert.equal(await page.locator('#titlebar #theme').count(), 1, "appearance is in the app/title bar");
    assert.equal(await page.locator('#titlebar #export-btn').count(), 1, "export is in the app/title bar");
    assert.ok(await page.locator('#window-controls').isVisible());
    // Explicit themes must override Windows, persist through restart, and reach native chrome.
    await page.selectOption('#theme', 'dark');
    assert.equal(await page.evaluate(() => getComputedStyle(document.body).backgroundColor), 'rgb(2, 12, 27)');
    assert.ok((await page.evaluate(() => window.__calls)).some(c => c[0] === 'WindowSetDarkTheme'));
    if (shots) await page.screenshot({ path: join(shots, `unified-bar-dark-${scheme}-system.png`) });
    await page.reload();
    await page.waitForFunction(() => document.getElementById('targets').value === '192.168.50.0/24');
    assert.equal(await page.inputValue('#theme'), 'dark');
    assert.equal(await page.evaluate(() => getComputedStyle(document.body).backgroundColor), 'rgb(2, 12, 27)');
    await page.selectOption('#theme', 'light');
    assert.equal(await page.evaluate(() => getComputedStyle(document.body).backgroundColor), 'rgb(245, 247, 249)');
    assert.ok((await page.evaluate(() => window.__calls)).some(c => c[0] === 'WindowSetLightTheme'));
    await page.selectOption('#theme', 'auto');
    const otherScheme = scheme === 'dark' ? 'light' : 'dark';
    await page.emulateMedia({ colorScheme: otherScheme });
    await page.waitForFunction(expected => getComputedStyle(document.body).backgroundColor === expected,
      otherScheme === 'dark' ? 'rgb(2, 12, 27)' : 'rgb(245, 247, 249)');
    await page.waitForFunction(expected => window.__calls.filter(c => c[0] === 'WindowSetBackgroundColour').at(-1).slice(1, 4).join(',') === expected,
      otherScheme === 'dark' ? '2,12,27' : '245,247,249');
    await page.emulateMedia({ colorScheme: scheme });
    await page.click('#win-max');
    await page.waitForFunction(() => document.getElementById('win-max').getAttribute('aria-label') === 'Restore');
    await page.click('#win-max');
    await page.waitForFunction(() => document.getElementById('win-max').getAttribute('aria-label') === 'Maximize');
    assert.equal(updateRequests, 0, "update checks must be explicit");
    await page.click("#check-updates");
    await page.waitForFunction(() => document.querySelector("#ztg-update-dialog [role=status]")?.textContent.includes("Update available: 0.5.0"));
    await page.click('#ztg-update-dialog button:has-text("View release and downloads")');
    assert.deepEqual((await page.evaluate(() => window.__calls)).find(c => c[0] === "BrowserOpenURL"),
      ["BrowserOpenURL", "https://github.com/zerotrustgarage/tools/releases/tag/scanner-v0.5.0"]);
    await page.click('#ztg-update-dialog button:has-text("Close")');
    assert.equal(updateRequests, 1);

    // Scan streams rows in and finishes.
    await page.click("#scan-btn");
    await page.waitForSelector("#rows tr:nth-child(5)");
    await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));
    assert.equal(await page.locator("#rows tr").count(), 5);
    assert.match(await page.textContent("#status-text"), /5 of 254 up/);

    // Device-supplied HTML is shown as text, never executed or parsed.
    await page.click('#rows tr[data-ip="192.168.50.40"]');
    await page.waitForSelector("#detail:not([hidden])");
    assert.ok((await page.textContent("#detail")).includes('<img src=x onerror="window.__pwned=1">Camera'));
    assert.equal(await page.evaluate(() => window.__pwned), undefined);
    assert.equal(await page.locator("#detail img").count(), 0);
    assert.match(await page.textContent("#detail"), /NDAA section 889/);

    // Open in browser goes through the bound method with host and port.
    await page.click('#detail button:has-text("Open in browser")');
    assert.deepEqual((await page.evaluate(() => window.__calls)).find((c) => c[0] === "OpenWeb"), ["OpenWeb", "192.168.50.40", 80]);

    if (shots) await page.screenshot({ path: join(shots, `ui-${scheme}.png`) });

    // Filters.
    await page.fill("#filter", "printer");
    assert.equal(await page.locator("#rows tr").count(), 1);
    await page.fill("#filter", "");
    await page.check("#findings-only");
    assert.equal(await page.locator("#rows tr").count(), 1);
    await page.uncheck("#findings-only");
    await page.selectOption("#type-filter", "Windows host");
    assert.equal(await page.locator("#rows tr").count(), 1);
    await page.selectOption("#type-filter", "");

    // Sort by name, descending on second click.
    await page.click('th[data-sort="name"]');
    await page.click('th[data-sort="name"]');
    assert.equal(await page.getAttribute('th[data-sort="name"]', "aria-sort"), "descending");

    // Unresponsive hosts appear on request.
    await page.check("#show-down");
    await page.waitForSelector('#rows tr[data-ip="192.168.50.2"]');

    // Export.
    await page.fill("#site", "Client North");
    await page.click("#export-btn");
    await page.click('button[data-export="csv"]');
    await page.waitForSelector("#toast:not([hidden])");
    assert.match(await page.textContent("#toast"), /Saved .*ztg-scan\.csv/);

    // HTML is a complete printable report, independent of the down-host grid toggle.
    await page.uncheck("#show-down");
    await page.click("#export-btn");
    await page.click('button[data-export="html"]');
    await page.waitForFunction(() => window.__calls.filter((c) => c[0] === "Export").some((c) => c[1] === "html"));
    const htmlExport = (await page.evaluate(() => window.__calls)).filter((c) => c[0] === "Export" && c[1] === "html").at(-1);
    assert.equal(htmlExport[2], true, "HTML export always includes down hosts");
    assert.ok((await page.evaluate(() => window.__calls)).some((c) => c[0] === "SetSite" && c[1] === "Client North"), "site label is passed before export");
    await page.waitForFunction(() => document.getElementById("toast").textContent.includes("ztg-scan.html"));

    // Public range needs explicit confirmation; cancel sends nothing more.
    await page.fill("#targets", "8.8.8.8");
    await page.click("#scan-btn");
    await page.waitForSelector("#modal:not([hidden])");
    await page.click("#modal-cancel");
    let starts = (await page.evaluate(() => window.__calls)).filter((c) => c[0] === "StartScan");
    assert.equal(starts.at(-1)[1].allow_public, false);
    await page.click("#scan-btn");
    await page.waitForSelector("#modal:not([hidden])");
    await page.click("#modal-ok");
    await page.waitForFunction(() => window.__calls.filter((c) => c[0] === "StartScan").at(-1)[1].allow_public === true);

    // Settings persist into the request.
    await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));
    await page.click("#settings-btn");
    await page.uncheck('[data-probe="mdns"]');
    await page.fill("#ports", "80,443");
    await page.click("#settings-close");
    await page.fill("#targets", "192.168.50.0/24");
    await page.click("#scan-btn");
    starts = (await page.evaluate(() => window.__calls)).filter((c) => c[0] === "StartScan");
    assert.equal(starts.at(-1)[1].probes.mdns, false);
    assert.equal(starts.at(-1)[1].ports, "80,443");

    // SNMPv3: off at launch, credentials sent with the scan, passphrases never stored.
    await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));
    await page.click("#settings-btn");
    assert.equal(await page.isChecked("#snmp-on"), false);
    assert.equal(await page.isVisible("#snmp-user"), false);
    await page.check("#snmp-on");
    await page.fill("#snmp-user", "noc-ro");
    await page.selectOption("#snmp-auth", "SHA-512");
    await page.fill("#snmp-auth-pass", "auth-secret-1");
    await page.fill("#snmp-priv-pass", "priv-secret-1");
    await page.click("#settings-close");
    await page.click("#scan-btn");
    starts = (await page.evaluate(() => window.__calls)).filter((c) => c[0] === "StartScan");
    const snmpReq = starts.at(-1)[1];
    assert.equal(snmpReq.probes.snmp, true);
    assert.deepEqual(snmpReq.snmp, { username: "noc-ro", auth_protocol: "SHA-512", auth_passphrase: "auth-secret-1", priv_protocol: "AES", priv_passphrase: "priv-secret-1" });
    const saved = await page.evaluate(() => JSON.stringify(localStorage));
    assert.ok(!saved.includes("secret"), "passphrase persisted: " + saved);
    assert.ok(saved.includes("noc-ro"), "username not remembered");
    await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));
    await page.click('#rows tr[data-ip="192.168.50.1"]');
    assert.match(await page.textContent("#detail"), /FGT60FTK2309XXXX/);
    assert.match(await page.textContent("#detail"), /MDF rack 1/);
    if (shots) await page.screenshot({ path: join(shots, `ui-snmp-${scheme}.png`) });

    // After a reload SNMP is off again and the passphrases are gone.
    await page.reload();
    await page.waitForFunction(() => document.getElementById("targets").value !== "");
    await page.click("#settings-btn");
    assert.equal(await page.isChecked("#snmp-on"), false);
    await page.check("#snmp-on");
    assert.equal(await page.inputValue("#snmp-user"), "noc-ro");
    assert.equal(await page.inputValue("#snmp-auth-pass"), "");

    // ---------- Columns ----------
    await page.uncheck("#snmp-on");
    await page.click("#settings-close");
    await page.click("#scan-btn");
    await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));
    await page.keyboard.press("Escape"); // no detail pane
    const thWidth = (key) => page.evaluate((k) => document.querySelector(`#grid th[data-col="${k}"]`).getBoundingClientRect().width, key);

    // The table is exactly as wide as its columns; it does not stretch to the window.
    const widths = await page.evaluate(() => ({
      grid: document.getElementById("grid").getBoundingClientRect().width,
      cols: [...document.querySelectorAll("#grid thead th")].reduce((n, th) => n + th.getBoundingClientRect().width, 0),
      wrap: document.querySelector(".grid-wrap").getBoundingClientRect().width,
    }));
    assert.ok(Math.abs(widths.grid - widths.cols) < 2, `grid ${widths.grid} vs columns ${widths.cols}`);
    assert.ok(widths.grid < widths.wrap - 50, `grid ${widths.grid} stretched to ${widths.wrap}`);

    // Drag the Name column's edge 80px to the right; sorting must not change.
    const sortBefore = await page.getAttribute('th[data-sort="name"]', "aria-sort");
    const w0 = await thWidth("name");
    const handle = await page.locator('#grid th[data-col="name"] .resize').boundingBox();
    await page.mouse.move(handle.x + handle.width / 2, handle.y + handle.height / 2);
    await page.mouse.down();
    await page.mouse.move(handle.x + handle.width / 2 + 40, handle.y + handle.height / 2, { steps: 4 });
    await page.mouse.move(handle.x + handle.width / 2 + 80, handle.y + handle.height / 2, { steps: 4 });
    await page.mouse.up();
    const w1 = await thWidth("name");
    assert.ok(Math.abs(w1 - (w0 + 80)) <= 3, `name width ${w0} -> ${w1}, want +80`);
    assert.equal(await page.getAttribute('th[data-sort="name"]', "aria-sort"), sortBefore);

    // Double-click the edge: fit to the widest name (shorter than the dragged width).
    await page.dblclick('#grid th[data-col="name"] .resize');
    const w2 = await thWidth("name");
    assert.ok(w2 < w1 && w2 >= 100, `fit width ${w2} (dragged ${w1})`);
    const names = await page.evaluate(() => [...document.querySelectorAll('#rows td[data-col="name"]')].every((td) => td.scrollWidth <= td.clientWidth));
    assert.ok(names, "a name is clipped after fitting");

    // Column chooser: hide MAC, show Serial.
    await page.click("#columns-btn");
    await page.uncheck('#columns-menu input[data-col="mac"]');
    await page.check('#columns-menu input[data-col="serial"]');
    await page.keyboard.press("Escape");
    assert.equal(await page.locator('#grid th[data-col="mac"]').count(), 0);
    assert.equal(await page.locator('#rows td[data-col="mac"]').count(), 0);
    assert.equal((await page.textContent('#rows tr[data-ip="192.168.50.1"] td[data-col="serial"]')).trim(), "FGT60FTK2309XXXX");

    // Export this view: exactly the visible columns and the filtered rows, in order.
    await page.fill("#filter", "192.168.50.");
    await page.selectOption("#type-filter", "Firewall");
    await page.click("#export-btn");
    await page.click('button[data-export="view"]');
    await page.waitForFunction(() => window.__calls.some((c) => c[0] === "ExportTable"));
    const [, headers, rows] = (await page.evaluate(() => window.__calls)).filter((c) => c[0] === "ExportTable").at(-1);
    const shownHeaders = await page.$$eval("#grid thead th", (ths) => ths.map((th) => th.dataset.col));
    assert.equal(headers.length, shownHeaders.length);
    assert.ok(headers.includes("Serial") && !headers.includes("MAC address"), "headers " + headers);
    assert.equal(rows.length, 1);
    assert.equal(rows[0][headers.indexOf("IP address")], "192.168.50.1");
    assert.equal(rows[0][headers.indexOf("Serial")], "FGT60FTK2309XXXX");
    await page.fill("#filter", "");
    await page.selectOption("#type-filter", "");
    if (shots) await page.screenshot({ path: join(shots, `ui-columns-${scheme}.png`) });

    // The layout survives a restart.
    await page.reload();
    await page.waitForSelector('#grid th[data-col="serial"]');
    assert.equal(await page.locator('#grid th[data-col="mac"]').count(), 0);
    const restored = await thWidth("name");
    assert.ok(Math.abs(restored - w2) <= 1, `name width not restored: ${restored} vs ${w2}; saved ${await page.evaluate(() => localStorage.getItem("ztg-scanner:layout"))}`);

    // Reset columns restores the defaults.
    await page.click("#columns-btn");
    await page.click("#columns-reset");
    assert.equal(await page.locator('#grid th[data-col="mac"]').count(), 1);
    assert.equal(await page.locator('#grid th[data-col="serial"]').count(), 0);
    assert.equal(Math.round(await thWidth("name")), 190);

    // ---------- Title bar and theme ----------
    // The desktop runtime is present (mock), so the app draws its own title bar.
    assert.equal(await page.isVisible("#titlebar"), true);
    assert.equal(await page.isVisible(".topbar .brand"), false, "the toolbar repeats the product name");
    assert.equal(await page.evaluate(() => getComputedStyle(document.getElementById("titlebar")).getPropertyValue("--wails-draggable").trim()), "drag");
    assert.equal(await page.evaluate(() => getComputedStyle(document.getElementById("win-close")).getPropertyValue("--wails-draggable").trim()), "no-drag");
    await page.click("#win-min");
    await page.click("#win-max");
    await page.waitForFunction(() => document.getElementById("win-max").getAttribute("aria-label") === "Restore");
    await page.click("#win-close");
    const windowCalls = (await page.evaluate(() => window.__calls)).map((c) => c[0]).filter((c) => /^Window(Minimise|ToggleMaximise)$|^Quit$/.test(c));
    assert.deepEqual(windowCalls, ["WindowMinimise", "WindowToggleMaximise", "Quit"]);

    // Theme: auto, then light, then dark, each overriding the Windows setting, and remembered.
    const bg = () => page.evaluate(() => getComputedStyle(document.body).backgroundColor);
    assert.equal(await page.inputValue("#theme"), "auto");
    await page.selectOption("#theme", "light");
    assert.equal(await page.getAttribute("html", "data-theme"), "light");
    assert.equal(await bg(), "rgb(245, 247, 249)");
    // The native window background follows the theme, so a light window never flashes dark.
    assert.deepEqual((await page.evaluate(() => window.__calls)).filter((c) => c[0] === "WindowSetBackgroundColour").at(-1), ["WindowSetBackgroundColour", 245, 247, 249, 255]);
    await page.selectOption("#theme", "dark");
    assert.equal(await page.getAttribute("html", "data-theme"), "dark");
    assert.equal(await bg(), "rgb(2, 12, 27)");
    if (shots) await page.screenshot({ path: join(shots, `ui-titlebar-dark-from-${scheme}.png`), clip: { x: 0, y: 0, width: 1320, height: 140 } });
    await page.reload();
    await page.waitForSelector("#titlebar:not([hidden])");
    assert.equal(await page.getAttribute("html", "data-theme"), "dark", "theme not remembered");
    await page.selectOption("#theme", "auto");
    assert.equal(await page.getAttribute("html", "data-theme"), null);
    assert.equal(await bg(), scheme === "dark" ? "rgb(2, 12, 27)" : "rgb(245, 247, 249)");

    // Site inventories: device annotations are applied, searchable, and saved
    // in the scan rather than in browser settings.
    await page.click("#scan-btn");
    await page.waitForFunction(() => document.getElementById("status-text").textContent.startsWith("Done:"));
    await page.fill("#site", "Clinic");
    await page.click('#rows tr[data-ip="192.168.50.20"]');
    await page.fill("#device-notes", '<img src=x onerror="window.__pwned=1">Owner Alice');
    await page.fill("#device-tags", "owner:Alice, location:MDF, cui:inside");
    await page.check("#device-favorite");
    await page.click("#apply-notes");
    await page.waitForFunction(() => window.__calls.some(c => c[0] === "SetAnnotation"));
    await page.check("#favorites-only");
    assert.equal(await page.locator("#rows tr").count(), 1);
    await page.uncheck("#favorites-only");
    await page.fill("#filter", "cui:inside");
    assert.equal(await page.locator("#rows tr").count(), 1);
    await page.fill("#filter", "");
    await page.click("#save-scan");
    await page.waitForFunction(() => window.__savedScan?.site === "Clinic");
    const savedScan = await page.evaluate(() => window.__savedScan);
    assert.equal(savedScan.hosts.find(h => h.ip === "192.168.50.20").favorite, true);
    assert.equal(savedScan.hosts.length, 6, "save must include unresponsive addresses even when hidden");
    assert.ok(!JSON.stringify(savedScan).includes("secret"), "scan persisted a credential");

    // Fixed actions use the selected address. Diagnostic output remains text.
    await page.click('#detail button[data-action="rdp"]');
    await page.click('#detail button[data-action="ping"]');
    await page.waitForFunction(() => document.getElementById("diagnostics-output").textContent.includes("Reply from"));
    assert.equal(await page.locator("#diagnostics img").count(), 0);
    assert.deepEqual((await page.evaluate(() => window.__calls)).filter(c => c[0] === "DeviceAction").at(-1), ["DeviceAction", "ping", "192.168.50.20", false]);
    await page.click("#diagnostics-close");
    await page.click('#detail button[data-action="wake"]');
    await page.click("#modal-cancel");
    assert.equal((await page.evaluate(() => window.__calls)).filter(c => c[0] === "WakeOnLAN").length, 0);
    await page.click('#detail button[data-action="wake"]');
    await page.click("#modal-ok");
    await page.waitForFunction(() => window.__calls.some(c => c[0] === "WakeOnLAN"));

    // Compare changes, address moves, missing hosts and unvisited addresses.
    await page.click("#compare-scan");
    await page.waitForSelector('#comparison:not([hidden])');
    assert.match(await page.textContent("#comparison-counts"), /1 new.*1 missing.*1 changed.*1 unchanged.*1 not assessed/);
    assert.match(await page.textContent("#comparison-list"), /Previous address: 192.168.50.19/);
    assert.equal(await page.locator("#comparison img").count(), 0);
    await page.selectOption("#change-filter", "missing");
    assert.equal(await page.locator("#comparison-list li").count(), 1);
    assert.match(await page.textContent("#comparison-list"), /<img src=x/);
    assert.equal(await page.evaluate(() => window.__pwned), undefined);
    if (shots) await page.screenshot({ path: join(shots, `ui-comparison-${scheme}.png`) });
    await page.click("#comparison-close");

    // A separate site clears annotations; opening the saved file restores them.
    await page.click("#settings-btn");
    await page.check("#snmp-on");
    await page.fill("#snmp-auth-pass", "previous-site-auth");
    await page.fill("#snmp-priv-pass", "previous-site-priv");
    await page.click("#settings-close");
    await page.click("#new-site");
    await page.waitForFunction(() => document.querySelectorAll("#rows tr").length === 0);
    assert.equal(await page.isChecked("#snmp-on"), false);
    assert.equal(await page.inputValue("#snmp-auth-pass"), "");
    assert.equal(await page.inputValue("#snmp-priv-pass"), "");
    await page.click("#load-scan");
    await page.waitForFunction(() => document.getElementById("site").value === "Clinic");
    await page.click('#rows tr[data-ip="192.168.50.20"]');
    assert.equal(await page.isChecked("#device-favorite"), true);
    assert.match(await page.inputValue("#device-notes"), /Owner Alice/);
    await page.fill("#site", "Unsaved rename");
    await page.click("#new-site");
    await page.waitForSelector("#modal:not([hidden])");
    await page.click("#modal-cancel");
    assert.equal(await page.inputValue("#site"), "Unsaved rename");

    await page.setViewportSize({ width: 960, height: 640 });
    const clippedControls = await page.$$eval("#titlebar button, #titlebar select, .inventory-bar button, .filters button, .filters select", nodes => nodes.filter(n => n.getBoundingClientRect().right > innerWidth).map(n => n.id));
    assert.deepEqual(clippedControls, [], "inventory controls outside the minimum window");

    assert.deepEqual(errors, [], "page errors");
    console.log(`ok  ${scheme} scheme`);
    await page.close();
    await targetSetTests(scheme);
    console.log(`ok  ${scheme} target sets`);
    await gentleTests(scheme);
    console.log(`ok  ${scheme} gentle mode`);
    await identificationTests(scheme);
    console.log(`ok  ${scheme} identification probes`);
    await ipv6Tests(scheme);
    console.log(`ok  ${scheme} IPv6 neighbors`);
    await openWithTests(scheme);
    console.log(`ok  ${scheme} open with`);
    await scheduleTests(scheme);
    console.log(`ok  ${scheme} scheduled rescans`);
    await linuxTests(scheme);
    console.log(`ok  ${scheme} Linux wording`);
  }
} catch (e) {
  failed = true;
  console.error(e);
} finally {
  await browser.close();
  server.close();
}
process.exit(failed ? 1 : 0);
