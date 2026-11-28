// src/approval.js
//
// The approve -> execute flow, kept free of Express and pg so it can be tested
// with plain fakes (see test/approval.test.js).
//
// Rules enforced here, matching the go-agent Safety Gate:
//   - only a decision whose status is 'proposed' can be approved; the
//     'proposed' -> 'approved' change is one atomic UPDATE, so a decision is
//     approved (and executed) at most once;
//   - the go-agent is called with the shared service token and the action type
//     stored in the database, never one taken from the request.

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export function isDecisionId(id) {
  return typeof id === "string" && UUID_RE.test(id);
}

// Returns a function that calls the go-agent's POST /execute with the token.
export function createAgentClient({ baseUrl, token, fetchImpl = fetch }) {
  return async function callAgent({ decisionId, actionType }) {
    const response = await fetchImpl(`${baseUrl}/execute`, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${token}`,
      },
      body: JSON.stringify({ decisionId, actionType }),
    });
    const data = await response.json().catch(() => ({}));
    return { ok: response.ok, status: response.status, data };
  };
}

/**
 * Approve a proposed decision and run it through the go-agent Safety Gate.
 * Returns { httpStatus, body, executed, actionType }.
 *
 * @param {string} id
 * @param {object} deps
 * @param {(id: string) => Promise<object|null>} deps.getDecision
 * @param {(id: string) => Promise<object|null>} deps.markApproved  proposed -> approved, atomically; null if not proposed
 * @param {(req: {decisionId: string, actionType: string}) => Promise<{ok: boolean, status: number, data: object}>} deps.callAgent
 * @param {(id: string, status: string) => Promise<unknown>} deps.setStatus
 * @param {(id: string, outcome: string) => Promise<unknown>} deps.recordOutcome
 */
export async function approveAndExecute(id, deps) {
  if (!isDecisionId(id)) {
    return { httpStatus: 400, body: { error: `'${id}' is not a valid decision ID.` }, executed: false };
  }

  const decision = await deps.getDecision(id);
  if (!decision) {
    return { httpStatus: 404, body: { error: `Decision with ID ${id} not found.` }, executed: false };
  }

  const approved = await deps.markApproved(id);
  if (!approved) {
    return {
      httpStatus: 409,
      body: {
        id,
        status: decision.status,
        error: `Decision ${id} is '${decision.status}'; only 'proposed' decisions can be approved.`,
      },
      executed: false,
    };
  }

  const actionType = approved.action_type;
  let result;
  try {
    result = await deps.callAgent({ decisionId: id, actionType });
  } catch (err) {
    await deps.setStatus(id, "failed");
    await deps.recordOutcome(id, `Execution error: ${err.message}`);
    return { httpStatus: 502, body: { id, status: "failed", error: `go-agent unreachable: ${err.message}` }, executed: false };
  }

  if (!result.ok) {
    const errorMsg = result.data.error || result.data.Stdout || `HTTP ${result.status} from go-agent`;
    await deps.setStatus(id, "failed");
    await deps.recordOutcome(id, `Execution failed: ${errorMsg}`);
    return { httpStatus: 502, body: { id, status: "failed", error: errorMsg }, executed: false };
  }

  const outcomeText = result.data.Stdout || JSON.stringify(result.data);
  await deps.setStatus(id, "executed");
  await deps.recordOutcome(id, outcomeText);
  return {
    httpStatus: 200,
    body: { id, status: "executed", outcome: outcomeText, result: result.data },
    executed: true,
    actionType,
  };
}
