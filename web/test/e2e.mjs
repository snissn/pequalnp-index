#!/usr/bin/env node
// Standalone E2E verification harness for Formal Papers TreeDB WASM + OPFS web app.
// Usage: node web/test/e2e.mjs --dist <path-to-dist-site> [--out <screenshot-dir>] [--port 0] [--query theorem]

import http from "node:http";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const MIME = {
  ".html": "text/html; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".js": "application/javascript; charset=utf-8",
  ".mjs": "application/javascript; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".svg": "image/svg+xml",
  ".wasm": "application/wasm",
  ".gz": "application/gzip",
  ".log": "application/octet-stream",
  ".txt": "text/plain; charset=utf-8",
  ".png": "image/png",
  ".otf": "font/otf"
};

function parseArgs(argv) {
  const opts = {
    dist: process.env.DIST_DIR || "",
    out: process.env.SCREENSHOT_DIR || "/tmp/formal-papers-e2e",
    port: Number(process.env.PORT || 0),
    query: process.env.E2E_QUERY || ""
  };
  for (let i = 2; i < argv.length; i++) {
    const a = argv[i];
    if (a === "--dist" && argv[i + 1]) opts.dist = argv[++i];
    else if (a === "--out" && argv[i + 1]) opts.out = argv[++i];
    else if (a === "--port" && argv[i + 1]) opts.port = Number(argv[++i]);
    else if (a === "--query" && argv[i + 1]) opts.query = argv[++i];
  }
  if (!opts.dist) {
    const here = path.dirname(fileURLToPath(import.meta.url));
    opts.dist = path.resolve(here, "..");
  } else {
    opts.dist = path.resolve(opts.dist);
  }
  opts.out = path.resolve(opts.out);
  return opts;
}

function startStaticServer(rootDir, port) {
  return new Promise((resolve, reject) => {
    const server = http.createServer((req, res) => {
      const reqUrl = new URL(req.url || "/", "http://127.0.0.1");
      let rel = decodeURIComponent(reqUrl.pathname);
      if (rel === "/") rel = "/index.html";
      const filePath = path.resolve(rootDir, "." + rel);
      if (!filePath.startsWith(rootDir)) {
        res.writeHead(403);
        res.end("Forbidden");
        return;
      }
      fs.stat(filePath, (err, stat) => {
        if (err || !stat.isFile()) {
          res.writeHead(404);
          res.end("Not Found");
          return;
        }
        const ext = path.extname(filePath).toLowerCase();
        const contentType = MIME[ext] || "application/octet-stream";
        const rangeHeader = req.headers.range;
        if (rangeHeader && /^bytes=\d*-\d*$/.test(rangeHeader)) {
          const [, startStr, endStr] = rangeHeader.match(/^bytes=(\d*)-(\d*)$/) || [];
          const start = startStr ? Number(startStr) : 0;
          const end = endStr ? Math.min(stat.size - 1, Number(endStr)) : stat.size - 1;
          if (!Number.isSafeInteger(start) || !Number.isSafeInteger(end) || start < 0 || start > end || start >= stat.size) {
            res.writeHead(416, { "Content-Range": `bytes */${stat.size}` });
            res.end();
            return;
          }
          res.writeHead(206, {
            "Content-Type": contentType,
            "Content-Length": end - start + 1,
            "Content-Range": `bytes ${start}-${end}/${stat.size}`,
            "Accept-Ranges": "bytes",
            "Cache-Control": "no-store"
          });
          fs.createReadStream(filePath, { start, end }).pipe(res);
          return;
        }
        res.writeHead(200, {
          "Content-Type": contentType,
          "Content-Length": stat.size,
          "Accept-Ranges": "bytes",
          "Cache-Control": "no-store"
        });
        fs.createReadStream(filePath).pipe(res);
      });
    });
    server.on("error", reject);
    server.listen(port, "127.0.0.1", () => {
      const addr = server.address();
      resolve({ server, url: `http://127.0.0.1:${addr.port}/` });
    });
  });
}

async function loadPlaywright() {
  for (const modName of ["playwright", "playwright-core"]) {
    try {
      return await import(modName);
    } catch (_) {}
  }
  return null;
}

function assert(cond, msg) {
  if (!cond) throw new Error(`Assertion failed: ${msg}`);
}

async function main() {
  const opts = parseArgs(process.argv);
  assert(fs.existsSync(opts.dist), `dist directory does not exist: ${opts.dist}`);
  fs.mkdirSync(opts.out, { recursive: true });

  const pw = await loadPlaywright();
  if (!pw) {
    console.error("Playwright is not installed. Install with `npm install --no-save playwright` or set NODE_PATH to a Playwright install.");
    process.exit(2);
  }

  const { server, url } = await startStaticServer(opts.dist, opts.port);
  console.log(`[e2e] Serving ${opts.dist} at ${url}`);

  let browser;
  try {
    browser = await pw.chromium.launch({ headless: true });
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    const page = await context.newPage();

    const pageErrors = [];
    const consoleErrors = [];
    page.on("pageerror", err => pageErrors.push(String(err)));
    page.on("console", msg => {
      if (msg.type() === "error") {
        const text = msg.text();
        // Ignore Chromium's own network-layer log for the intentionally mocked 403 GitHub API route.
        if (text.includes("status of 403") && text.includes("api.github.com")) return;
        if (text === "Failed to load resource: the server responded with a status of 403 ()") return;
        consoleErrors.push(text);
      }
    });

    // Mock GitHub Releases API with HTTP 403 to verify silent graceful degradation.
    let gh403Hit = false;
    await page.route("https://api.github.com/repos/snissn/formal-papers/**", route => {
      gh403Hit = true;
      route.fulfill({
        status: 403,
        contentType: "application/json",
        body: JSON.stringify({ message: "API rate limit exceeded" })
      });
    });

    // Mock raw.githubusercontent.com so offline E2E runs still test the source viewer deterministically.
    await page.route("https://raw.githubusercontent.com/snissn/formal-papers/**", route => {
      route.fulfill({
        status: 200,
        contentType: "text/plain; charset=utf-8",
        body: Array.from({ length: 60 }, (_, i) => `-- Lean 4 line ${i + 1}`).join("\n")
      });
    });

    // 1. Initial load: OPFS hydration from .tar.gz
    console.log("[e2e] 1. Initial load & OPFS hydration...");
    await page.goto(url, { waitUntil: "domcontentloaded" });
    await page.waitForSelector('body[data-app-state="ready"]', { timeout: 60000 });

    const firstState = await page.evaluate(() => window.__formalPapersState);
    assert(firstState && firstState.ready === true, "app state should be ready");
    assert(firstState.cached === false, `expected first visit cached=false, got ${firstState.cached}`);
    assert(firstState.total > 0, `expected total > 0 declarations, got ${firstState.total}`);
    console.log(`[e2e] Hydrated ${firstState.total} declarations (cached=${firstState.cached}, lastElapsedMs=${firstState.lastElapsedMs})`);

    // 2. Realtime search query
    const firstCardName = await page.locator(".result-card .card-name").first().textContent();
    const searchTerm = opts.query || (firstCardName || "").split(".").pop() || "theorem";
    console.log(`[e2e] 2. Searching for "${searchTerm}"...`);
    await page.fill("#search-input", searchTerm);
    await page.waitForTimeout(200);
    const afterSearch = await page.evaluate(() => window.__formalPapersState);
    assert(afterSearch.hitsCount > 0, `expected hits for "${searchTerm}", got 0`);

    // 3. Facet click
    console.log("[e2e] 3. Testing facet filter...");
    const firstKindBtn = page.locator("#kind-facets .facet-chip").first();
    if (await firstKindBtn.count()) {
      await firstKindBtn.click();
      await page.waitForTimeout(150);
      assert((await page.locator("#active-filter-pills .active-pill").count()) >= 1, "expected active filter pill");
    }

    // 4. Open Detail Inspector Drawer
    console.log("[e2e] 4. Opening Detail Inspector drawer...");
    await page.locator(".result-card").first().click();
    await page.waitForSelector("#inspector-drawer:not([hidden])", { timeout: 5000 });
    const drawerTitle = await page.locator("#drawer-title").textContent();
    assert(drawerTitle && drawerTitle.trim().length > 0, "drawer title should be populated");
    const importText = await page.locator("#drawer-import-code").textContent();
    assert(importText && importText.includes("import "), `expected import snippet, got "${importText}"`);

    // Capture desktop screenshot with drawer open (or close first for clean workspace + drawer)
    await page.keyboard.press("Escape");
    await page.waitForSelector("#inspector-drawer[hidden]", { timeout: 5000 });

    // 4b. Open OPFS Storage & Live Piece-Map Inspector modal
    console.log("[e2e] 4b. Testing OPFS Storage & Piece-Map Inspector modal...");
    assert(await page.locator("#opfs-modal[hidden]").count() === 1, "OPFS modal should be hidden by default");
    await page.locator("#opfs-inspector-btn").click();
    await page.waitForSelector("#opfs-modal:not([hidden])", { timeout: 5000 });
    assert((await page.locator("#opfs-segments .segment-row").count()) >= 1, "expected at least one segment row in OPFS modal");
    await page.keyboard.press("Escape");
    await page.waitForSelector("#opfs-modal[hidden]", { timeout: 5000 });

    const desktopPng = path.join(opts.out, "desktop-1440.png");
    await page.screenshot({ path: desktopPng, fullPage: false });
    console.log(`[e2e] Saved ${desktopPng}`);

    // 5. Reload and verify OPFS cache hit
    console.log("[e2e] 5. Reloading to verify OPFS cache hit...");
    const tReload = Date.now();
    await page.reload({ waitUntil: "domcontentloaded" });
    await page.waitForSelector('body[data-app-state="ready"]', { timeout: 30000 });
    const reloadMs = Date.now() - tReload;
    const reloadState = await page.evaluate(() => window.__formalPapersState);
    assert(reloadState && reloadState.cached === true, `expected reload cached=true, got ${reloadState?.cached}`);
    console.log(`[e2e] Reload cache hit confirmed (cached=true, reloadMs=${reloadMs}ms)`);

    // 6. Mobile viewport (390x844) + zero horizontal overflow
    console.log("[e2e] 6. Verifying mobile viewport (390x844)...");
    await page.setViewportSize({ width: 390, height: 844 });
    await page.waitForTimeout(150);
    const overflow = await page.evaluate(() => ({
      scrollWidth: document.documentElement.scrollWidth,
      innerWidth: window.innerWidth
    }));
    assert(
      overflow.scrollWidth <= overflow.innerWidth,
      `horizontal overflow on mobile: scrollWidth=${overflow.scrollWidth} > innerWidth=${overflow.innerWidth}`
    );
    const mobilePng = path.join(opts.out, "mobile-390.png");
    await page.screenshot({ path: mobilePng, fullPage: false });
    console.log(`[e2e] Saved ${mobilePng}`);

    // 7. Verify zero console/page errors & 403 fallback exercised
    assert(pageErrors.length === 0, `pageerror(s): ${pageErrors.join("; ")}`);
    assert(consoleErrors.length === 0, `console.error(s): ${consoleErrors.join("; ")}`);
    console.log(`[e2e] PASS (gh403FallbackTested=${gh403Hit}, zero page/console errors)`);
  } finally {
    if (browser) await browser.close();
    server.close();
  }
}

main().catch(err => {
  console.error("[e2e] FAIL:", err);
  process.exit(1);
});
