// Runs a Go test binary compiled to js/wasm in a dedicated worker of headless
// Chromium, streams what it writes, and exits with its exit code.
//
//	GOOS=js GOARCH=wasm go test -exec "node $PWD/opfstest/run.mjs" -run Opfs .
//	node opfstest/run.mjs flob.test.wasm -test.v -test.run Opfs
//
// The first argument is the binary, the rest are its arguments. Environment
// variables whose names start with FLOB_, and GODEBUG and GOTRACEBACK, are
// passed to it. wasm_exec.js is the one of the Go toolchain in use ($GOROOT,
// or `go env GOROOT`), never a copy.
//
// The browser is the Chromium of the pinned playwright-core, found as
// Playwright finds it (PLAYWRIGHT_BROWSERS_PATH), or FLOB_CHROMIUM when set.
// Each run has a profile of its own on disk, removed afterwards, so the
// Origin Private File System is a real directory and starts empty.
import { execFileSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";

const here = dirname(fileURLToPath(import.meta.url));
const [binary, ...argv] = process.argv.slice(2);
if (!binary) {
	console.error("usage: run.mjs <test binary> [args...]");
	process.exit(2);
}

function wasmExec() {
	const goroot = process.env.GOROOT || execFileSync("go", ["env", "GOROOT"], { encoding: "utf8" }).trim();
	for (const dir of ["lib/wasm", "misc/wasm"]) {
		const path = join(goroot, dir, "wasm_exec.js");
		if (existsSync(path)) {
			return path;
		}
	}
	throw new Error(`no wasm_exec.js under ${goroot}`);
}

const env = {};
for (const [k, v] of Object.entries(process.env)) {
	if (k.startsWith("FLOB_") || k === "GODEBUG" || k === "GOTRACEBACK") {
		env[k] = v;
	}
}

const page = `<!doctype html>
<meta charset="utf-8">
<script>
window.flobStart = (start) => {
	const w = new Worker("/worker.js");
	let q = Promise.resolve();
	w.onmessage = (e) => {
		const m = e.data;
		if (m.type === "out") q = q.then(() => flobOut(m.text));
		else if (m.type === "exit") q = q.then(() => flobExit(m.code));
	};
	w.onerror = (e) => {
		q = q.then(() => flobOut("worker error: " + e.message + "\\n")).then(() => flobExit(2));
	};
	w.postMessage(start);
};
</script>`;

const files = {
	"/": ["text/html", Buffer.from(page)],
	"/worker.js": ["text/javascript", readFileSync(join(here, "worker.js"))],
	"/wasm_exec.js": ["text/javascript", readFileSync(wasmExec())],
	"/test.wasm": ["application/wasm", readFileSync(binary)],
};
const server = createServer((req, res) => {
	const file = files[new URL(req.url, "http://localhost").pathname];
	if (!file) {
		res.writeHead(404).end();
		return;
	}
	res.writeHead(200, { "content-type": file[0], "cache-control": "no-store" }).end(file[1]);
});
await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
const origin = `http://127.0.0.1:${server.address().port}`;

const profile = mkdtempSync(join(tmpdir(), "flob-opfs-"));
let context;
async function finish(code) {
	try {
		await context?.close();
	} catch {}
	server.close();
	rmSync(profile, { recursive: true, force: true });
	process.exit(code);
}

const timeout = Number(process.env.FLOB_OPFS_TIMEOUT_SECONDS || 1200);
const timer = setTimeout(() => {
	process.stderr.write(`run.mjs: no exit after ${timeout}s\n`);
	finish(124);
}, timeout * 1000);

try {
	context = await chromium.launchPersistentContext(profile, {
		headless: true,
		executablePath: process.env.FLOB_CHROMIUM || undefined,
	});
	const tab = context.pages()[0] ?? (await context.newPage());
	tab.on("crash", () => {
		process.stderr.write("run.mjs: the page crashed\n");
		finish(2);
	});
	await tab.exposeFunction("flobOut", (text) => {
		process.stdout.write(text);
	});
	await tab.exposeFunction("flobExit", (code) => {
		clearTimeout(timer);
		finish(code);
	});
	await tab.goto(origin + "/");
	await tab.evaluate((start) => window.flobStart(start), { argv, env });
} catch (err) {
	process.stderr.write(`run.mjs: ${err && err.stack ? err.stack : err}\n`);
	clearTimeout(timer);
	finish(2);
}
