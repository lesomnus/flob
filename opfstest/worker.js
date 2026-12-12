// A dedicated worker that runs one Go program compiled to js/wasm.
//
// The first message it receives is {argv, env}. It answers with messages
// {type: "out", text} for what the program writes to stdout and stderr, and
// one {type: "exit", code} when the program exits. The Go tests of the OPFS
// store start this same worker from inside a worker to run a child they can
// terminate.
"use strict";

importScripts("/wasm_exec.js");

{
	const decoder = new TextDecoder("utf-8");
	globalThis.fs.writeSync = (fd, buf) => {
		const text = decoder.decode(buf, { stream: true });
		if (text !== "") {
			postMessage({ type: "out", text });
		}
		return buf.length;
	};
}

onmessage = async (e) => {
	onmessage = null;
	const { argv, env } = e.data;
	const go = new Go();
	go.argv = ["flob.test", ...argv];
	go.env = env;
	go.exit = (code) => postMessage({ type: "exit", code });
	try {
		const { instance } = await WebAssembly.instantiateStreaming(fetch("/test.wasm"), go.importObject);
		// The tests read how large the linear memory has grown.
		globalThis.flobWasmMemory = instance.exports.mem;
		await go.run(instance);
	} catch (err) {
		postMessage({ type: "out", text: `worker: ${err && err.stack ? err.stack : err}\n` });
		postMessage({ type: "exit", code: 2 });
	}
};
