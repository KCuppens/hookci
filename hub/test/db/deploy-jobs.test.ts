import { env } from "cloudflare:workers";
import { beforeEach, describe, expect, it } from "vitest";
import { bind } from "../../src/db/bindings";
import { listDeployJobs } from "../../src/db/deploy-jobs";
import { getRun, insertRun, type NewRun } from "../../src/db/runs";
import { tenantDb } from "../../src/db/tenant";
import { clearTables } from "./helpers";

const SHA = "a".repeat(40);
const t = () => tenantDb(env.DB, 1);

function run(runId: string, patch: Partial<NewRun>): NewRun {
  return {
    run_id: runId,
    repo_id: 100,
    sha: SHA,
    ref: "refs/heads/staging",
    event: "push",
    pr_number: null,
    env: null,
    attempt: 1,
    trigger_id: runId,
    agent_id: "agt_1",
    state: "success",
    reason: null,
    author_login: null,
    commit_title: null,
    started_at: null,
    finished_at: null,
    duration_ms: null,
    log_key: null,
    ...patch,
  };
}

async function checks(patch: Partial<NewRun> = {}) {
  await insertRun(t(), run("checks-run", patch));
  const row = await getRun(t(), "checks-run");
  if (!row) throw new Error("run not recorded");
  return row;
}

async function trigger(envName: string, attempt: number, status: string, runId: string | null, reason: string | null = null) {
  await env.DB.prepare(
    `INSERT INTO deploy_triggers (installation_id, repo, sha, env, attempt, event, ref, trigger_id, agent_id, run_id, checks_run_id, status, reason, created_at, updated_at)
    VALUES (1, 'acme/app', ?1, ?2, ?3, 'push', 'refs/heads/staging', ?4, 'agt_1', ?5, 'checks-run', ?6, ?7, 1, 1)`,
  )
    .bind(SHA, envName, attempt, `trg-${envName}-${attempt}`, runId, status, reason)
    .run();
}

beforeEach(async () => {
  await clearTables();
  await bind(t(), 100, "checks", "agt_1");
  await bind(t(), 100, "deploy:staging", "agt_1");
  await bind(t(), 100, "deploy:production", "agt_1");
});

describe("listDeployJobs", () => {
  it("mirrors the accepted deploy run and links it; the other env was not triggered", async () => {
    const checksRun = await checks();
    await insertRun(t(), run("deploy-run", { env: "staging", state: "running", started_at: 5, duration_ms: 1200 }));
    await trigger("staging", 1, "accepted", "deploy-run");
    const jobs = await listDeployJobs(t(), checksRun);
    expect(jobs.map((j) => [j.name, j.state, j.deploy_run_id ?? null, j.step])).toEqual([
      ["deploy:production", "skipped", null, "not a deploy branch, or no deploy paths changed"],
      ["deploy:staging", "running", "deploy-run", null],
    ]);
    expect(jobs[1]?.duration_ms).toBe(1200);
  });

  it("shows the latest attempt, and a rejected one as skipped with the agent's reason", async () => {
    const checksRun = await checks();
    await insertRun(t(), run("deploy-run", { env: "staging", state: "failed" }));
    await trigger("staging", 1, "accepted", "deploy-run");
    await trigger("staging", 2, "rejected", null, "no deploy paths changed");
    const staging = (await listDeployJobs(t(), checksRun)).find((j) => j.name === "deploy:staging");
    expect([staging?.state, staging?.step, staging?.deploy_run_id ?? null]).toEqual(["skipped", "no deploy paths changed", null]);
  });

  it("a sent trigger is queued; an unfinished push with no trigger yet is pending", async () => {
    const queued = await checks({ state: "running" });
    await trigger("staging", 1, "sent", null);
    const jobs = await listDeployJobs(t(), queued);
    expect(jobs.map((j) => [j.name, j.state])).toEqual([
      ["deploy:production", "pending"],
      ["deploy:staging", "queued"],
    ]);
  });

  it("skips every deploy for a pull request and for failed checks", async () => {
    const pr = await checks({ event: "pull_request", ref: "refs/pull/1/head", pr_number: 1 });
    expect((await listDeployJobs(t(), pr)).map((j) => [j.state, j.step])).toEqual([
      ["skipped", "deploys run on pushes"],
      ["skipped", "deploys run on pushes"],
    ]);
    await clearTables();
    await bind(t(), 100, "deploy:staging", "agt_1");
    const failed = await checks({ state: "failed" });
    expect((await listDeployJobs(t(), failed)).map((j) => [j.state, j.step])).toEqual([["skipped", "checks did not pass"]]);
  });

  it("adds nothing to a deploy run's own jobs or to a repo without deploy bindings", async () => {
    const deploy = await checks({ env: "staging" });
    expect(await listDeployJobs(t(), deploy)).toEqual([]);
    await clearTables();
    await bind(t(), 100, "checks", "agt_1");
    expect(await listDeployJobs(t(), await checks())).toEqual([]);
  });
});
