import { test } from "node:test";
import assert from "node:assert/strict";
import { approveAndExecute, createAgentClient, isDecisionId } from "../src/approval.js";

const ID = "3f2b8c1e-9a4d-4e6f-8b2a-1c5d7e9f0a12";

// In-memory stand-in for the decisions table with the same atomic rules as db.js.
function fakeDb(initial) {
  const rows = new Map(Object.entries(initial));
  return {
    rows,
    getDecision: async (id) => (rows.has(id) ? { id, ...rows.get(id) } : null),
    markApproved: async (id) => {
      const row = rows.get(id);
      if (!row || row.status !== "proposed") return null;
      row.status = "approved";
      return { id, action_type: row.action_type, status: "approved" };
    },
    setStatus: async (id, status) => {
      rows.get(id).status = status;
    },
    recordOutcome: async (id, outcome) => {
      rows.get(id).outcome = outcome;
    },
  };
}

function okAgent(calls) {
  return async (req) => {
    calls.push(req);
    return { ok: true, status: 200, data: { Command: "ccloud [cluster scale]", Stdout: "[dry-run] command not executed" } };
  };
}

test("rejects an ID that is not a UUID without touching the database", async () => {
  const db = fakeDb({});
  let looked = false;
  const result = await approveAndExecute("not-a-uuid", { ...db, getDecision: async () => { looked = true; }, callAgent: okAgent([]) });
  assert.equal(result.httpStatus, 400);
  assert.equal(looked, false);
});

test("returns 404 for an unknown decision", async () => {
  const db = fakeDb({});
  const result = await approveAndExecute(ID, { ...db, callAgent: okAgent([]) });
  assert.equal(result.httpStatus, 404);
});

test("approves a proposed decision, sends the stored action type, and records the outcome", async () => {
  const db = fakeDb({ [ID]: { status: "proposed", action_type: "scale_up" } });
  const calls = [];
  const result = await approveAndExecute(ID, { ...db, callAgent: okAgent(calls) });
  assert.equal(result.httpStatus, 200);
  assert.equal(result.executed, true);
  assert.deepEqual(calls, [{ decisionId: ID, actionType: "scale_up" }]);
  assert.equal(db.rows.get(ID).status, "executed");
  assert.equal(db.rows.get(ID).outcome, "[dry-run] command not executed");
});

test("a second approval of the same decision is refused and does not call the agent", async () => {
  const db = fakeDb({ [ID]: { status: "proposed", action_type: "backup" } });
  const calls = [];
  await approveAndExecute(ID, { ...db, callAgent: okAgent(calls) });
  const replay = await approveAndExecute(ID, { ...db, callAgent: okAgent(calls) });
  assert.equal(replay.httpStatus, 409);
  assert.equal(calls.length, 1);
});

for (const status of ["rejected", "executed", "failed", "approved", "executing"]) {
  test(`a '${status}' decision cannot be approved`, async () => {
    const db = fakeDb({ [ID]: { status, action_type: "scale_up" } });
    const calls = [];
    const result = await approveAndExecute(ID, { ...db, callAgent: okAgent(calls) });
    assert.equal(result.httpStatus, 409);
    assert.equal(calls.length, 0);
    assert.equal(db.rows.get(ID).status, status);
  });
}

test("marks the decision failed when the Safety Gate refuses it", async () => {
  const db = fakeDb({ [ID]: { status: "proposed", action_type: "scale_up" } });
  const refused = async () => ({ ok: false, status: 401, data: { error: "missing or invalid service token" } });
  const result = await approveAndExecute(ID, { ...db, callAgent: refused });
  assert.equal(result.httpStatus, 502);
  assert.equal(result.body.error, "missing or invalid service token");
  assert.equal(db.rows.get(ID).status, "failed");
});

test("marks the decision failed when the go-agent is unreachable", async () => {
  const db = fakeDb({ [ID]: { status: "proposed", action_type: "backup" } });
  const down = async () => { throw new Error("connect ECONNREFUSED 127.0.0.1:5005"); };
  const result = await approveAndExecute(ID, { ...db, callAgent: down });
  assert.equal(result.httpStatus, 502);
  assert.equal(db.rows.get(ID).status, "failed");
});

test("the agent client sends the bearer token and a JSON body", async () => {
  let seen;
  const fetchImpl = async (url, init) => {
    seen = { url, init };
    return { ok: true, status: 200, json: async () => ({ Stdout: "ok" }) };
  };
  const callAgent = createAgentClient({ baseUrl: "http://localhost:5005", token: "s3cret", fetchImpl });
  const res = await callAgent({ decisionId: ID, actionType: "backup" });
  assert.equal(res.ok, true);
  assert.equal(seen.url, "http://localhost:5005/execute");
  assert.equal(seen.init.headers.Authorization, "Bearer s3cret");
  assert.equal(seen.init.headers["Content-Type"], "application/json");
  assert.deepEqual(JSON.parse(seen.init.body), { decisionId: ID, actionType: "backup" });
});

test("isDecisionId accepts UUIDs only", () => {
  assert.equal(isDecisionId(ID), true);
  assert.equal(isDecisionId("drop table decisions"), false);
  assert.equal(isDecisionId(undefined), false);
});
