import { TERMINAL } from "../slack/badge";
import { type BindingRow, deployEnv } from "./bindings";
import type { JobLogRow, RunRow } from "./runs";
import type { TenantDb } from "./tenant";

interface TriggerState {
	env: string;
	status: "sent" | "accepted" | "rejected";
	reason: string | null;
	run_id: string | null;
}

interface DeployRunState {
	run_id: string;
	state: string;
	started_at: number | null;
	duration_ms: number | null;
}

function jobFor(run: RunRow, name: string, fields: Pick<JobLogRow, "state" | "step" | "duration_ms"> & Partial<JobLogRow>): JobLogRow {
	return {
		run_id: run.run_id,
		name,
		step_index: null,
		steps_total: null,
		log_key: null,
		log_bytes: null,
		log_truncated: 0,
		logs_local: 0,
		...fields,
	};
}

/**
 * One `deploy:<env>` row per deployment binding of the repo, for a checks run: it mirrors the deploy run the run's
 * pass chained (state, duration, a link to that run) and says why when no deploy ran. A deploy run's own jobs and
 * runs without bindings get none. The rows are not stored: the deploy engine stays the source of truth.
 */
export async function listDeployJobs(t: TenantDb, run: RunRow): Promise<JobLogRow[]> {
	if (run.env !== null) return [];
	const bindings = await t.all<Pick<BindingRow, "target">>(
		"SELECT target FROM repo_bindings WHERE installation_id = ?1 AND repo_id = ?2 AND target LIKE 'deploy:%' ORDER BY target",
		run.repo_id,
	);
	if (bindings.length === 0) return [];

	// The latest attempt per env of the deploys this run chained.
	const triggers = await t.all<TriggerState & { attempt: number }>(
		"SELECT env, status, reason, run_id, attempt FROM deploy_triggers WHERE installation_id = ?1 AND checks_run_id = ?2 ORDER BY attempt ASC",
		run.run_id,
	);
	const latest = new Map<string, TriggerState>();
	for (const trigger of triggers) latest.set(trigger.env, trigger);

	const deployRunIds = [...latest.values()].flatMap((x) => (x.run_id === null ? [] : [x.run_id]));
	const deployRuns = new Map<string, DeployRunState>();
	for (const id of deployRunIds) {
		const row = await t.first<DeployRunState>("SELECT run_id, state, started_at, duration_ms FROM runs WHERE installation_id = ?1 AND run_id = ?2", id);
		if (row) deployRuns.set(id, row);
	}

	const finished = [...TERMINAL].some((s) => s === run.state);
	const jobs: JobLogRow[] = [];
	for (const binding of bindings) {
		const envName = deployEnv(binding.target);
		if (envName === null) continue;
		const name = binding.target;
		const trigger = latest.get(envName);
		if (trigger?.status === "accepted" && trigger.run_id !== null) {
			const deploy = deployRuns.get(trigger.run_id);
			jobs.push(
				jobFor(run, name, {
					state: deploy?.state ?? "queued",
					step: null,
					duration_ms: deploy?.duration_ms ?? null,
					started_at: deploy?.started_at ?? null,
					deploy_run_id: trigger.run_id,
				}),
			);
		} else if (trigger?.status === "rejected") {
			jobs.push(jobFor(run, name, { state: "skipped", step: trigger.reason ?? "the agent rejected the deploy", duration_ms: null }));
		} else if (trigger) {
			jobs.push(jobFor(run, name, { state: "queued", step: null, duration_ms: null }));
		} else if (run.event !== "push") {
			jobs.push(jobFor(run, name, { state: "skipped", step: "deploys run on pushes", duration_ms: null }));
		} else if (!finished) {
			jobs.push(jobFor(run, name, { state: "pending", step: null, duration_ms: null }));
		} else {
			const why = run.state === "success" ? "not a deploy branch, or no deploy paths changed" : "checks did not pass";
			jobs.push(jobFor(run, name, { state: "skipped", step: why, duration_ms: null }));
		}
	}
	return jobs;
}
