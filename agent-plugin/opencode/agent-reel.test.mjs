import { afterEach, expect, test } from "bun:test";
import { EventEmitter } from "node:events";
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import * as mod from "./agent-reel.mjs";

const plugin = mod.default;
const SECRET = "SENTINEL-5e1f";
const input = { client: {}, project: { id: SECRET, worktree: SECRET }, directory: `/tmp/${SECRET}`, worktree: `/tmp/${SECRET}`, $: undefined };

// A fake spawner: records argv at spawn time and the stdin JSON at end().
// exit "end" makes a child exit as soon as its stdin is closed (synchronously);
// exit "never" keeps it in flight until the test calls finish().
function fake({ exit = "end" } = {}) {
  const spawns = [];
  const spawner = argv => {
    const child = new EventEmitter();
    const stdin = new EventEmitter();
    const record = { argv, raw: undefined, child };
    stdin.end = data => {
      record.raw = data;
      if (exit === "end") child.emit("exit", 0, null);
    };
    child.stdin = stdin;
    child.unref = () => {};
    spawns.push(record);
    return child;
  };
  return { spawner, spawns, events: () => spawns.map(s => JSON.parse(s.raw)) };
}

async function setup(opts = {}) {
  const f = fake(opts);
  const clock = { t: 1000 };
  const hooks = await plugin(input, { spawn: f.spawner, now: () => clock.t });
  const bus = (type, properties) => hooks.event({ event: { id: "evt", type, properties } });
  return { ...f, clock, hooks, bus };
}

const ev = (event, session, extra = {}) => ({ v: 1, agent: "opencode", event, session, ...extra });
const created = (bus, id, parentID) => bus("session.created", { info: { id, ...(parentID ? { parentID } : {}), directory: `/w/${SECRET}`, title: SECRET, projectID: SECRET } });
const idleBoth = async (bus, sessionID) => {
  await bus("session.status", { sessionID, status: { type: "idle" } });
  await bus("session.idle", { sessionID });
};
const toolPart = (bus, sessionID, callID, status, tool = "bash") =>
  bus("message.part.updated", {
    part: { id: "prt_1", sessionID, messageID: "msg_1", type: "tool", callID, tool, state: { status, input: { command: SECRET }, output: SECRET, title: SECRET, metadata: { output: SECRET } } },
  });

// The tests run as inside a Zellij session, whatever terminal runs them.
for (const k of ["TMUX", "AREEL_HOOK_LOG", "AREEL_HOOK"]) delete process.env[k];
process.env.ZELLIJ_SESSION_NAME = "work";
const saved = { ...process.env };
afterEach(() => {
  for (const k of Object.keys(process.env)) if (!(k in saved)) delete process.env[k];
  Object.assign(process.env, saved);
});

test("module has exactly one export, the default plugin function", () => {
  expect(Object.keys(mod)).toEqual(["default"]);
  expect(typeof mod.default).toBe("function");
});

test("outside Zellij and tmux nothing is registered, unless a log is wanted", async () => {
  for (const [env, hooked] of [
    [{}, false],
    [{ ZELLIJ_SESSION_NAME: "", TMUX: "" }, false],
    [{ TMUX_PANE: "%1", ZELLIJ_PANE_ID: "0" }, false],
    [{ ZELLIJ_SESSION_NAME: "work" }, true],
    [{ TMUX: "/tmp/tmux-1000/default,1,0" }, true],
    [{ AREEL_HOOK_LOG: "/tmp/hook.log" }, true],
  ]) {
    delete process.env.ZELLIJ_SESSION_NAME;
    Object.assign(process.env, env);
    const f = fake();
    const hooks = await plugin(input, { spawn: f.spawner });
    expect([env, Object.keys(hooks).length > 0]).toEqual([env, hooked]);
    await hooks.event?.({ event: { id: "evt", type: "session.created", properties: { info: { id: "ses_1" } } } });
    expect(f.spawns.length).toBe(hooked ? 1 : 0);
    for (const k of Object.keys(env)) delete process.env[k];
  }
});

test("root sessions start a session, child sessions a subagent", async () => {
  const t = await setup();
  await created(t.bus, "ses_root");
  await created(t.bus, "ses_child", "ses_root");
  await created(t.bus, "ses_root"); // repeated: nothing
  expect(t.spawns.map(s => s.argv)).toEqual([["areel", "hook", "generic"], ["areel", "hook", "generic"]]);
  expect(t.events()).toEqual([
    ev("session.start", "ses_root"),
    ev("subagent.start", "ses_child", { subagent: { id: "ses_child", parent: "ses_root" } }),
  ]);
});

test("prompt then both idle events end the turn once; idle without prompt is silent", async () => {
  const t = await setup();
  await created(t.bus, "ses_root");
  await t.hooks["chat.message"]({ sessionID: "ses_root", agent: "build", model: { providerID: SECRET, modelID: SECRET }, messageID: "msg_1" }, { message: { id: "msg_1" }, parts: [{ type: "text", text: SECRET }] });
  await idleBoth(t.bus, "ses_root");
  await idleBoth(t.bus, "ses_root");
  await t.bus("session.status", { sessionID: "ses_root", status: { type: "busy" } });
  expect(t.events()).toEqual([ev("session.start", "ses_root"), ev("prompt", "ses_root"), ev("turn.end", "ses_root")]);
});

test("an unknown session is a root: its prompt and turn are sent", async () => {
  const t = await setup();
  await idleBoth(t.bus, "ses_old");
  await t.hooks["chat.message"]({ sessionID: "ses_old" }, {});
  await idleBoth(t.bus, "ses_old");
  expect(t.events()).toEqual([ev("prompt", "ses_old"), ev("turn.end", "ses_old")]);
});

test("a child session sends no prompt and one subagent.end", async () => {
  const t = await setup();
  await created(t.bus, "ses_child", "ses_root");
  await t.hooks["chat.message"]({ sessionID: "ses_child" }, { parts: [{ type: "text", text: SECRET }] });
  await idleBoth(t.bus, "ses_child");
  await idleBoth(t.bus, "ses_child");
  expect(t.events()).toEqual([
    ev("subagent.start", "ses_child", { subagent: { id: "ses_child", parent: "ses_root" } }),
    ev("subagent.end", "ses_child", { subagent: { id: "ses_child", parent: "ses_root" } }),
  ]);
});

test("tool parts: pending/running/running/completed send start and end once", async () => {
  const t = await setup();
  for (const status of ["pending", "running", "running", "completed", "completed"]) await toolPart(t.bus, "ses_root", "call_1", status);
  await toolPart(t.bus, "ses_root", "call_2", "running", "read");
  await toolPart(t.bus, "ses_root", "call_2", "error", "read");
  await t.bus("message.part.updated", { part: { type: "text", sessionID: "ses_root", text: SECRET } });
  expect(t.events()).toEqual([
    ev("tool.start", "ses_root", { tool: { name: "bash" } }),
    ev("tool.end", "ses_root", { tool: { name: "bash" } }),
    ev("tool.start", "ses_root", { tool: { name: "read" } }),
    ev("tool.error", "ses_root", { tool: { name: "read" } }),
  ]);
});

test("tool parts of child sessions are dropped", async () => {
  const t = await setup();
  await created(t.bus, "ses_child", "ses_root");
  for (const status of ["running", "completed"]) await toolPart(t.bus, "ses_child", "call_c", status);
  expect(t.events()).toEqual([ev("subagent.start", "ses_child", { subagent: { id: "ses_child", parent: "ses_root" } })]);
});

test("the call dedupe map is bounded to 512 entries", async () => {
  const t = await setup();
  for (let i = 0; i < 513; i++) {
    t.clock.t += 1000; // keep the bucket full
    await toolPart(t.bus, "ses_root", `call_${i}`, "running");
  }
  t.clock.t += 1000;
  await toolPart(t.bus, "ses_root", "call_0", "running"); // forgotten: sent again
  await toolPart(t.bus, "ses_root", "call_512", "running"); // remembered: not sent
  expect(t.spawns.length).toBe(514);
});

test("permission asked and replied", async () => {
  const t = await setup();
  await t.bus("permission.asked", { id: "per_1", sessionID: "ses_root", permission: "bash", patterns: [SECRET], metadata: { command: SECRET }, always: [SECRET], tool: { messageID: "msg_1", callID: "call_1" } });
  await t.bus("permission.replied", { sessionID: "ses_root", requestID: "per_1", reply: "reject" });
  await t.bus("permission.replied", { sessionID: "ses_root", requestID: "per_1", reply: "once" });
  await t.bus("permission.replied", { sessionID: "ses_root", permissionID: "per_1", response: "deny" });
  await t.bus("permission.replied", { sessionID: "ses_root", permissionID: "per_1", response: "always" });
  await t.bus("permission.replied", { sessionID: "ses_root", requestID: "per_1" });
  await t.bus("permission.asked", { id: "per_2", sessionID: "ses_root" });
  expect(t.events()).toEqual([
    ev("permission.request", "ses_root", { tool: { name: "bash" } }),
    ev("permission.reply", "ses_root", { status: "denied" }),
    ev("permission.reply", "ses_root", { status: "ok" }),
    ev("permission.reply", "ses_root", { status: "denied" }),
    ev("permission.reply", "ses_root", { status: "ok" }),
    ev("permission.reply", "ses_root"),
    ev("permission.request", "ses_root"),
  ]);
});

test("compaction start and end", async () => {
  const t = await setup();
  const output = { context: [], prompt: undefined };
  await t.hooks["experimental.session.compacting"]({ sessionID: "ses_root" }, output);
  await t.bus("session.compacted", { sessionID: "ses_root" });
  expect(output).toEqual({ context: [], prompt: undefined });
  expect(t.events()).toEqual([ev("compaction.start", "ses_root"), ev("compaction.end", "ses_root")]);
});

test("dispose ends every root session, once", async () => {
  const t = await setup();
  await created(t.bus, "ses_a");
  await created(t.bus, "ses_b");
  await created(t.bus, "ses_child", "ses_a");
  await t.hooks["chat.message"]({ sessionID: "ses_c" }, {});
  const before = t.spawns.length;
  await t.hooks.dispose();
  await t.hooks.dispose();
  expect(t.events().slice(before)).toEqual([ev("session.end", "ses_a"), ev("session.end", "ses_b"), ev("session.end", "ses_c")]);
});

test("rate limit: 33 events in one tick make 32 spawns, then 8 per second", async () => {
  const t = await setup();
  for (let i = 0; i < 33; i++) await t.hooks["chat.message"]({ sessionID: "ses_root" }, {});
  expect(t.spawns.length).toBe(32);
  t.clock.t += 125; // one token
  await t.hooks["chat.message"]({ sessionID: "ses_root" }, {});
  await t.hooks["chat.message"]({ sessionID: "ses_root" }, {});
  expect(t.spawns.length).toBe(33);
  t.clock.t += 60_000; // refills to the burst, not beyond
  for (let i = 0; i < 40; i++) await t.hooks["chat.message"]({ sessionID: "ses_root" }, {});
  expect(t.spawns.length).toBe(65);
});

test("in-flight cap: at most 4 children, the next event starts when one exits or fails", async () => {
  const t = await setup({ exit: "never" });
  for (let i = 0; i < 6; i++) await toolPart(t.bus, "ses_root", `call_${i}`, "running", `t${i}`);
  expect(t.spawns.length).toBe(4);
  t.spawns[2].child.stdin.emit("error", new Error("EPIPE")); // not an exit
  expect(t.spawns.length).toBe(4);
  t.spawns[0].child.emit("exit", 0, null);
  t.spawns[0].child.emit("exit", 0, null); // counted once
  expect(t.spawns.length).toBe(5);
  t.spawns[1].child.emit("error", new Error("ENOENT"));
  t.spawns[1].child.emit("exit", 1, null); // the same child: still one slot
  expect(t.spawns.length).toBe(6);
  for (let i = 6; i < 9; i++) await toolPart(t.bus, "ses_root", `call_${i}`, "running", `t${i}`);
  expect(t.spawns.length).toBe(6); // 4 still running
  expect(t.events().map(e => e.tool.name)).toEqual(["t0", "t1", "t2", "t3", "t4", "t5"]);
});

// Runs waves of parallel tools whose children take childMs, on a fake clock.
async function waves({ parallel, count, toolMs, childMs }) {
  const t = await setup({ exit: "never" });
  let settled = 0, peak = 0;
  const ends = []; // exit time of each spawn, in spawn order
  const note = () => {
    while (ends.length < t.spawns.length) ends.push(t.clock.t + childMs);
    peak = Math.max(peak, t.spawns.length - settled);
  };
  const advance = ms => {
    const to = t.clock.t + ms;
    for (note(); settled < ends.length && ends[settled] <= to; note()) {
      t.clock.t = ends[settled];
      t.spawns[settled++].child.emit("exit", 0, null);
    }
    t.clock.t = to;
  };
  const wanted = [];
  for (let w = 0; w < count; w++) {
    for (const [status, event] of [["running", "tool.start"], ["completed", "tool.end"]]) {
      for (let i = 0; i < parallel; i++) {
        await toolPart(t.bus, "ses_root", `call_${w}_${i}`, status, `t${w}_${i}`);
        wanted.push(`${event} t${w}_${i}`);
        note();
      }
      advance(toolMs);
    }
  }
  return { wanted, sent: t.events().map(e => `${e.event} ${e.tool.name}`), peak };
}

test("parallel tools lose nothing, start in order and never run over 4 children", async () => {
  // 32 at once is the whole burst, which takes 4 s to refill.
  for (const [parallel, toolMs] of [[1, 1000], [4, 1000], [8, 1000], [32, 4000]]) {
    const r = await waves({ parallel, count: 5, toolMs, childMs: 15 });
    expect(r.sent).toEqual(r.wanted);
    expect(r.peak).toBe(Math.min(parallel, 4));
  }
});

test("an event that waited over a second is dropped, not sent late", async () => {
  const t = await setup({ exit: "never" });
  for (let i = 0; i < 5; i++) await toolPart(t.bus, "ses_root", `call_${i}`, "running", `t${i}`);
  t.clock.t += 600;
  await toolPart(t.bus, "ses_root", "call_5", "running", "t5");
  t.clock.t += 401; // t4 has waited 1001 ms, t5 401 ms
  t.spawns[0].child.emit("exit", 0, null);
  expect(t.events().map(e => e.tool.name)).toEqual(["t0", "t1", "t2", "t3", "t5"]);
});

test("children that never exit: 4 processes and at most 32 waiting events", async () => {
  const t = await setup({ exit: "never" });
  const start = (t, i) => toolPart(t.bus, "ses_root", `call_${i}`, "running", `t${i}`);
  for (let i = 0; i < 32; i++) await start(t, i); // the burst: 4 run, 28 wait
  t.clock.t += 1000;
  for (let i = 32; i < 40; i++) await start(t, i); // 4 more fit, 4 overflow
  expect(t.spawns.length).toBe(4);
  for (let i = 0; i < t.spawns.length; i++) t.spawns[i].child.emit("exit", 0, null);
  expect(t.events().map(e => e.tool.name)).toEqual(Array.from({ length: 36 }, (_, i) => `t${i}`));

  const stuck = await setup({ exit: "never" });
  for (let i = 0; i < 1000; i++) {
    stuck.clock.t += 125;
    await start(stuck, i);
  }
  expect(stuck.spawns.length).toBe(4);
  stuck.spawns[0].child.emit("exit", 0, null); // only the last second is left
  expect(stuck.events()[4].tool.name).toBe("t991");
});

test("a queue full of late events makes room for a fresh one", async () => {
  const t = await setup({ exit: "never" });
  for (let i = 0; i < 32; i++) await toolPart(t.bus, "ses_root", `call_${i}`, "running", `t${i}`);
  t.clock.t += 500;
  for (let i = 32; i < 36; i++) await toolPart(t.bus, "ses_root", `call_${i}`, "running", `t${i}`); // 32 wait
  t.clock.t += 1001;
  await toolPart(t.bus, "ses_root", "call_36", "running", "fresh");
  t.spawns[0].child.emit("exit", 0, null);
  expect(t.events().slice(4).map(e => e.tool.name)).toEqual(["fresh"]);
});

test("session ends go out at once behind stuck children, a full queue and an empty bucket", async () => {
  const t = await setup({ exit: "never" });
  await created(t.bus, "ses_a");
  await created(t.bus, "ses_b");
  for (let i = 0; i < 30; i++) await toolPart(t.bus, "ses_a", `call_${i}`, "running");
  t.clock.t += 500; // 4 tokens: 4 run, 32 wait, none left
  for (let i = 30; i < 100; i++) await toolPart(t.bus, "ses_a", `call_${i}`, "running");
  expect(t.spawns.length).toBe(4);
  await t.hooks.dispose();
  expect(t.events().slice(4)).toEqual([ev("session.end", "ses_a"), ev("session.end", "ses_b")]);
  t.clock.t += 125; // one token: the ends took none
  await toolPart(t.bus, "ses_c", "call_c", "running");
  for (let i = 0; i < t.spawns.length; i++) t.spawns[i].child.emit("exit", 0, null);
  // Nothing that waited before the session ends follows them.
  expect(t.events().slice(6)).toEqual([ev("tool.start", "ses_c", { tool: { name: "bash" } })]);
});

test("waiting session ends keep their reserve of 8 children, also over a second dispose", async () => {
  const ends = n => Array.from({ length: n }, (_, i) => ev("session.end", `ses_${i}`));
  const t = await setup({ exit: "never" });
  for (let i = 0; i < 12; i++) await created(t.bus, `ses_${i}`); // 4 run and stay stuck
  await t.hooks.dispose();
  await t.hooks.dispose();
  expect(t.events().slice(4)).toEqual(ends(4));
  for (let i = 4; i < 12; i++) {
    t.spawns[i].child.emit("exit", 0, null); // each exit starts the next end
    expect(t.events().slice(4)).toEqual(ends(Math.min(i + 1, 12)));
  }
  // Without stuck children the first exit already starts the ninth end.
  const free = await setup({ exit: "never" });
  for (let i = 0; i < 12; i++) await created(free.bus, `ses_${i}`);
  for (let i = 0; i < free.spawns.length; i++) free.spawns[i].child.emit("exit", 0, null);
  await free.hooks.dispose();
  expect(free.events().slice(12)).toEqual(ends(8));
  free.spawns[12].child.emit("exit", 0, null);
  expect(free.events().slice(12)).toEqual(ends(9));
});

test("a missing areel fails each admitted event once", async () => {
  const t = await setup({ exit: "never" });
  for (let i = 0; i < 100; i++) await toolPart(t.bus, "ses_root", `call_${i}`, "running");
  for (let i = 0; i < t.spawns.length; i++) t.spawns[i].child.emit("error", new Error("ENOENT"));
  expect(t.spawns.length).toBe(32); // the burst, no retries
});

test("no hook is awaited on the child and nothing throws out of a hook", async () => {
  const throwing = await plugin(input, { spawn: () => { throw new Error("spawn failed"); } });
  const broken = await plugin(input, { spawn: () => ({}) }); // no on/stdin
  for (const hooks of [throwing, broken]) {
    await hooks["chat.message"]({ sessionID: "ses_root" }, {});
    await hooks["experimental.session.compacting"]({ sessionID: "ses_root" }, {});
    await hooks.dispose();
    for (const arg of [undefined, null, {}, { event: null }, { event: { type: "session.created" } }, { event: { type: "session.created", properties: { info: null } } }, { event: { type: "message.part.updated", properties: { part: { type: "tool", state: null } } } }, { event: { type: "permission.replied", properties: null } }]) {
      await hooks.event(arg);
    }
    await hooks["chat.message"](undefined, undefined);
    await hooks["experimental.session.compacting"](null, null);
  }
  // A never-exiting child does not delay any hook.
  const t = await setup({ exit: "never" });
  const started = performance.now();
  await t.hooks["chat.message"]({ sessionID: "ses_root" }, {});
  await t.hooks["experimental.session.compacting"]({ sessionID: "ses_root" }, {});
  await t.hooks.dispose();
  expect(performance.now() - started).toBeLessThan(50);
  expect(t.spawns.length).toBe(3);
});

test("no content text reaches any payload", async () => {
  const t = await setup();
  const bus = t.bus;
  await created(bus, "ses_root");
  await created(bus, "ses_child", "ses_root");
  await t.hooks["chat.message"]({ sessionID: "ses_root", agent: SECRET, model: { providerID: SECRET, modelID: SECRET }, messageID: "msg_1", variant: SECRET }, { message: { id: "msg_1", summary: { title: SECRET } }, parts: [{ type: "text", text: SECRET }, { type: "file", url: `file:///${SECRET}`, filename: SECRET }] });
  await bus("message.updated", { info: { id: "msg_1", sessionID: "ses_root", role: "user", path: { cwd: SECRET, root: SECRET } } });
  await bus("message.part.updated", { part: { type: "text", sessionID: "ses_root", text: SECRET } });
  for (const status of ["pending", "running", "completed"]) await toolPart(bus, "ses_root", "call_1", status);
  await toolPart(bus, "ses_root", "call_2", "error");
  await bus("permission.asked", { id: "per_1", sessionID: "ses_root", permission: "edit", patterns: [`/src/${SECRET}.ts`], metadata: { filepath: SECRET, diff: SECRET }, always: [SECRET], tool: { messageID: "msg_1", callID: "call_1" } });
  await bus("permission.replied", { sessionID: "ses_root", requestID: "per_1", reply: "once", message: SECRET });
  await t.hooks["experimental.session.compacting"]({ sessionID: "ses_root" }, { context: [SECRET] });
  await bus("session.compacted", { sessionID: "ses_root" });
  await bus("session.error", { sessionID: "ses_root", error: { name: "UnknownError", data: { message: SECRET } } });
  await bus("session.updated", { info: { id: "ses_root", title: SECRET, directory: SECRET } });
  await idleBoth(bus, "ses_root");
  await idleBoth(bus, "ses_child");
  await t.hooks.dispose();
  expect(t.spawns.length).toBe(13);
  for (const s of t.spawns) {
    expect(s.raw).not.toContain(SECRET);
    expect(s.argv.join(" ")).not.toContain(SECRET);
  }
});

test("payloads stay under 2 KiB with hostile ids and names", async () => {
  const t = await setup();
  const huge = "\u0001\ud800".repeat(4096);
  const long = "a".repeat(128);
  const root = "b".repeat(128);
  await created(t.bus, long, root);
  await created(t.bus, "x".repeat(129)); // unusable id: nothing
  await t.bus("session.created", { info: { id: "ses_c2", parentID: huge } }); // child, parent not sent
  await toolPart(t.bus, root, "c".repeat(256), "running", huge);
  await toolPart(t.bus, root, "c".repeat(257), "running", huge); // unbounded call id: dropped
  await t.bus("permission.asked", { id: "p", sessionID: root, permission: huge });
  for (const s of t.spawns) expect(new TextEncoder().encode(s.raw).length).toBeLessThan(2048);
  expect(t.events().map(e => e.event)).toEqual(["subagent.start", "subagent.start", "tool.start", "permission.request"]);
  expect(t.events()[1].subagent).toEqual({ id: "ses_c2" });
  expect(t.events()[2].tool.name.length).toBe(64);
});

test("AREEL_HOOK off, 0 or false disables every hook", async () => {
  for (const value of ["off", "0", "false", " FALSE ", "Off"]) {
    process.env.AREEL_HOOK = value;
    const f = fake();
    expect(await plugin(input, { spawn: f.spawner })).toEqual({});
  }
  process.env.AREEL_HOOK = "on";
  expect(Object.keys(await plugin(input, {})).sort()).toEqual(["chat.message", "dispose", "event", "experimental.session.compacting"]);
});

test("the default spawner pipes the JSON to areel hook generic on PATH", async () => {
  const dir = mkdtempSync(join(tmpdir(), "areel-shim-"));
  try {
    const out = join(dir, "out");
    writeFileSync(join(dir, "areel"), `#!/bin/sh\nprintf '%s\\n' "$*" > "${out}.tmp"\ncat >> "${out}.tmp"\nmv "${out}.tmp" "${out}"\necho noise\necho noise >&2\n`);
    chmodSync(join(dir, "areel"), 0o755);
    process.env.PATH = `${dir}:${process.env.PATH}`;
    const hooks = await plugin(input, JSON.parse('{"some":"user options"}'));
    await hooks["chat.message"]({ sessionID: "ses_root" }, {});
    for (let i = 0; i < 200 && !existsSync(out); i++) await Bun.sleep(10);
    const [argv, json] = readFileSync(out, "utf8").split("\n");
    expect(argv).toBe("hook generic");
    expect(JSON.parse(json)).toEqual(ev("prompt", "ses_root"));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a missing areel binary is swallowed", async () => {
  const dir = mkdtempSync(join(tmpdir(), "areel-shim-"));
  try {
    process.env.PATH = dir; // empty: spawn fails with ENOENT
    const hooks = await plugin(input);
    for (let i = 0; i < 6; i++) await hooks["chat.message"]({ sessionID: "ses_root" }, {});
    await Bun.sleep(100);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
