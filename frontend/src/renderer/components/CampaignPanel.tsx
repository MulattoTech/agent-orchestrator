import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Button } from "./ui/button";
import {
	getCampaign,
 attemptCampaignRecovery,
 setCampaignLimits,
 setFleetMode, releaseFleet,
	postCampaignAction,
	setCampaignInterval,
	type CampaignView,
	type CampaignWorker,
} from "../lib/campaign-panel-client";

const requiredRoles = [
	{ key: "scope", label: "Scope and PR reuse" },
	{ key: "implementation", label: "Implementation" },
	{ key: "test", label: "Testing and evidence" },
	{ key: "review", label: "Independent review" },
] as const;

function roleKey(role: string): string {
	const normalized = role.toLowerCase().replace(/[^a-z]+/g, "_");
	if (normalized.includes("scope") || normalized.includes("pr")) return "scope";
	if (normalized.includes("implement") || normalized.includes("owner")) return "implementation";
	if (normalized.includes("test") || normalized.includes("evidence")) return "test";
	if (normalized.includes("review")) return "review";
	return normalized;
}

function stateLabel(worker: CampaignWorker): string {
	const state = worker.state.toLowerCase();
	if (state === "working") return "Working";
	if (state === "blocked") return "Blocked";
	if (state === "standby") return worker.issue_id ? "Assigned · standby" : "Standby";
	if (state === "finished") return "Finished";
	return worker.state;
}

function evidenceLabel(evidence: { source: string; summary: string; uri?: string }): string {
	return [evidence.source, evidence.summary, evidence.uri].filter(Boolean).join(" — ");
}

export function CampaignPanel({ projectId, onOpenSession }: { projectId: string; onOpenSession?: (id: string) => void }) {
 const [collapsed,setCollapsed]=useState(false);
 const [recovering,setRecovering]=useState<string|null>(null);
	const [view, setView] = useState<CampaignView | null>(null);
	const [loaded, setLoaded] = useState(false);
	const [busy, setBusy] = useState(false);
	const [error, setError] = useState<string | null>(null);
	const mutationActive = useRef(false);
	const mutationEpoch = useRef(0);
	const readSequence = useRef(0);
	const refresh = useCallback(async () => {
		if (mutationActive.current) return;
		const epoch = mutationEpoch.current;
		const sequence = ++readSequence.current;
		try {
			const next = await getCampaign(projectId);
			if (epoch === mutationEpoch.current && sequence === readSequence.current && !mutationActive.current) {
				setView(next);
				setError(null);
			}
		} catch (cause) {
			if (epoch === mutationEpoch.current && sequence === readSequence.current && !mutationActive.current) {
				setError(cause instanceof Error ? cause.message : "Could not refresh campaign status.");
			}
		} finally {
			setLoaded(true);
		}
	}, [projectId]);

	useEffect(() => {
		let active = true;
		let timer: number | undefined;
		const poll = async () => {
			if (mutationActive.current) return;
			const epoch = mutationEpoch.current;
			const sequence = ++readSequence.current;
			try {
				const next = await getCampaign(projectId);
				if (active && epoch === mutationEpoch.current && sequence === readSequence.current && !mutationActive.current) {
					setView(next);
					setError(null);
					if (next && timer === undefined) timer = window.setInterval(() => void poll(), 5000);
					if (!next && timer !== undefined) { window.clearInterval(timer); timer = undefined; }
				}
			} catch (cause) {
				if (active && epoch === mutationEpoch.current && sequence === readSequence.current && !mutationActive.current) setError(cause instanceof Error ? cause.message : "Could not refresh campaign status.");
			} finally {
				if (active) setLoaded(true);
			}
		};
		void poll();
		return () => { active = false; if (timer !== undefined) window.clearInterval(timer); };
	}, [projectId]);

	const act = async (action: "nudge" | "start" | "pause" | "resume" | "interval", minutes?: 0 | 5 | 10 | 15) => {
		mutationEpoch.current += 1;
		readSequence.current += 1;
		mutationActive.current = true;
		setBusy(true);
		setError(null);
		try {
			const next = action === "interval"
				? await setCampaignInterval(projectId, minutes ?? 0)
				: await postCampaignAction(projectId, action);
			if (next) setView(next);
		} catch (cause) {
			setError(cause instanceof Error ? cause.message : "Campaign action failed.");
		} finally {
			mutationActive.current = false;
			setBusy(false);
		}
	};

	const recover = async (ids: string[]) => {
  if(mutationActive.current || !ids.length) return;
  mutationEpoch.current++; readSequence.current++; mutationActive.current=true;setBusy(true);setError(null);
  try {
   for(const id of ids) {
    setRecovering(id);
    const latest=await getCampaign(projectId);
    if(!latest||latest.mode!=="RUNNING")break;
    if(latest.workers.find(w=>w.id===id)?.state!=="BLOCKED")continue;
    const next=await attemptCampaignRecovery(projectId,id);
    setView(next);
    if(next.mode!=="RUNNING") break;
    const detail=next.workers.find(w=>w.id===id)?.last_recovery ?? "";
    if(/capacity|spending reserve|budget policy|account usage|credential binding/i.test(detail)) break;
   }
  } catch(cause){setError(cause instanceof Error?cause.message:"Recovery request failed.");}
  finally {setRecovering(null);mutationActive.current=false;setBusy(false);}
 };
 const changeLimits=async(enable:boolean)=>{
  if(mutationActive.current)return;
  if(enable&&!window.confirm("Remove the local 8-worker cap and the $100 additional estimated API spending cap? OpenAI charges may continue without a local dollar limit. Provider limits still apply."))return;
  mutationEpoch.current++;readSequence.current++;mutationActive.current=true;setBusy(true);setError(null);
  try{setView(await setCampaignLimits(projectId,enable));}
  catch(cause){setError(cause instanceof Error?cause.message:"Could not change local limits.");}
  finally{mutationActive.current=false;setBusy(false);}
 };
 const fleetAction=async(mode?:"automatic"|"approval"|"off")=>{
  if(mutationActive.current)return;
  mutationEpoch.current++;readSequence.current++;mutationActive.current=true;setBusy(true);setError(null);
  try{setView(mode?await setFleetMode(projectId,mode):await releaseFleet(projectId));}
  catch(cause){setError(cause instanceof Error?cause.message:"Fleet action failed.");}
  finally{mutationActive.current=false;setBusy(false);}
 };
 const workersById = useMemo(() => new Map((view?.workers ?? []).map((worker) => [worker.id, worker])), [view?.workers]);
	if (!loaded || (!view && !error)) return null;
	if (!view && !error) return null;
	if (!view) return <CampaignStatusError error={error} onRetry={() => void refresh()} />;

	const current = view;
	const adoption = current.adopt_existing === true;
	const heading = adoption ? `${projectId} existing-fleet campaign` : "MJ-REQ-292 campaign";
	const action = current.mode === "RUNNING" ? "pause" : current.mode === "PAUSED" && !current.ever_started ? "start" : current.mode === "PAUSED" ? "resume" : null;
	const actionLabel = action === "start" ? "Start campaign" : action === "resume" ? "Resume campaign" : "Pause campaign";
	const fleet=current.fleet; const fleetObserved=Boolean(fleet?.observed_at&&!fleet.observed_at.startsWith("0001-")&&fleet.leader); const activeGap = fleetObserved?(fleet?.gap??0):Math.max(0, current.shortfall.active_target - current.shortfall.working);
	return (
		<section className="mx-3 my-2 shrink-0 max-h-[45%] overflow-y-auto overscroll-contain rounded-lg border border-border bg-surface p-3" data-testid="campaign-panel" aria-label={heading}>
			<div className="flex flex-wrap items-start justify-between gap-3">
				<div className="min-w-48 flex-1">
					<div className="flex items-center gap-2">
						<h2 className="text-sm font-semibold">{heading}</h2>
						<span className="rounded-full border border-border px-2 py-0.5 text-[11px] font-medium">{current.mode}</span>
					</div>
					<p className="mt-1 text-xs text-muted-foreground">Revision {current.revision} · {current.campaign_id}</p>
				</div>
				<div className="flex flex-wrap items-center gap-2">
					<Button size="sm" variant="secondary" type="button" disabled={busy || Boolean(error) || current.mode === "COMPLETED" || (adoption && current.mode !== "RUNNING")} onClick={() => void act("nudge")}>Nudge goals</Button>
					{action ? <Button size="sm" variant={action === "pause" ? "secondary" : "primary"} type="button" disabled={busy || Boolean(error)} onClick={() => void act(action)}>{actionLabel}</Button> : null}
					<Button size="sm" variant="quiet" type="button" disabled={busy} onClick={() => void refresh()}>Refresh</Button>
     <Button size="sm" variant="quiet" type="button" aria-expanded={!collapsed} onClick={()=>setCollapsed(v=>!v)}>{collapsed?"Expand campaign":"Collapse campaign"}</Button>
				</div>
			</div>
			{collapsed ? <p className="mt-2 text-xs text-muted-foreground">{current.shortfall.working} working · {current.shortfall.blocked} blocked · {activeGap} unfilled</p> : null}
   <div hidden={collapsed}>
   {error ? <p className="mt-2 text-xs text-destructive" role="alert">{error} Status may be stale; refresh before acting.</p> : null}
			{current.last_nudge_report?.at && !current.last_nudge_report.at.startsWith("0001-") ? <div className="mt-2 rounded-md border border-border px-2 py-1.5 text-xs" role="status"><p>Nudge at {current.last_nudge_report.at}: {current.last_nudge_report.changed} set, {current.last_nudge_report.preserved} preserved, {current.last_nudge_report.unavailable} unavailable.</p>{current.last_nudge_report.results.length ? <details className="mt-1"><summary className="cursor-pointer">Per-worker nudge results</summary><ul className="mt-1 space-y-1">{current.last_nudge_report.results.map((result) => <li key={result.worker_id} className="break-words">{result.worker_id} · {result.role} · {result.issue_id ?? "unassigned"} · {result.changed ? "goal set" : result.preserved ? "existing goal preserved" : "unavailable"}{result.detail ? ` · ${result.detail}` : ""}</li>)}</ul></details> : null}</div> : null}

			<div className="mt-3 grid grid-cols-2 gap-2 text-xs sm:grid-cols-4" aria-label="Worker counts">
				<Count label="Working" count={fleetObserved?fleet!.working:current.shortfall.working} />
				<Count label="Blocked" count={fleetObserved?fleet!.blocked:current.shortfall.blocked} />
				<Count label={fleetObserved?"Idle":"Standby"} count={fleetObserved?fleet!.idle:current.shortfall.standby} />
				<Count label="Active target gap" count={activeGap} />
			</div>
			{!fleetObserved && (current.shortfall.unfilled > 0 || current.shortfall.reason) ? <p className="mt-2 text-xs text-warning" role="status">{current.shortfall.unfilled} active worker slots unfilled{current.shortfall.reason ? ` · ${current.shortfall.reason}` : ""}</p> : null}

			<div className="mt-3 flex flex-wrap items-center gap-2 border-t border-border pt-3 text-xs">
				<label htmlFor={`campaign-nudge-interval-${projectId}`} className="font-medium">Goal nudge interval</label>
				<select id={`campaign-nudge-interval-${projectId}`} className="h-8 rounded-md border border-border bg-background px-2" value={current.nudge_interval_minutes} disabled={busy || Boolean(error) || current.mode !== "RUNNING"} onChange={(event) => void act("interval", Number(event.currentTarget.value) as 0 | 5 | 10 | 15)}>
					<option value={0}>Off</option><option value={5}>5 minutes</option><option value={10}>10 minutes</option><option value={15}>15 minutes</option>
				</select>
				<span className="text-muted-foreground">Runs only while the campaign is running.</span>
			</div>

			{adoption?<div className="mt-3 flex flex-wrap items-center justify-between gap-2 rounded border border-border px-3 py-2 text-xs">
  <div><p className="font-semibold">Local admission limits: {current.limits_unrestricted?"Unrestricted":"Enabled"}</p><p className="text-muted-foreground">{current.limits_unrestricted?"No local worker or dollar ceiling; provider quotas still apply.":"8 workers and existing $100 additional estimated API allowance."}</p></div>
  <Button type="button" size="sm" variant="secondary" disabled={busy||Boolean(error)} aria-pressed={Boolean(current.limits_unrestricted)} onClick={()=>void changeLimits(!current.limits_unrestricted)}>{current.limits_unrestricted?"Restore local limits":"Unrestrict local limits"}</Button>
 </div>:null}
 {adoption?<div className="mt-3 space-y-2 rounded border border-border px-3 py-2 text-xs">
  <div className="flex flex-wrap items-center justify-between gap-2"><span className="font-semibold">Project-wide fleet scaling</span>
  <select aria-label="Fleet scaling mode" value={fleet?.mode||"approval"} disabled={busy||Boolean(error)} onChange={e=>void fleetAction(e.currentTarget.value as "automatic"|"approval"|"off")}>
    <option value="automatic">Automatic</option><option value="approval">Approval-based</option><option value="off">Off</option>
  </select><Button type="button" size="sm" variant="secondary" disabled={busy||Boolean(error)||current.mode!=="RUNNING"||fleet?.mode==="off"} onClick={()=>void fleetAction()}>Release workers</Button></div>
  {fleetObserved?<p>Leader: {fleet!.leader_model || fleet!.leader} · Live workers: {fleet!.registered} · Dynamic demand target: {fleet!.target} · Uncovered issues: {fleet!.uncovered} · Failing PR heads: {fleet!.failed_ci} · Review candidates: {fleet!.awaiting_review}</p>:<p>Awaiting verified full-project inventory.</p>}
  {fleetObserved?<p>Native goals: {fleet!.native_goals} · Active: {fleet!.native_active} · Blocked: {fleet!.native_blocked} · Missing or unverified: {fleet!.native_missing} · Recovery candidates: {fleet!.recovery_candidates}</p>:null}
 {fleet?.board_audit?.counts?<div className="space-y-1">
 <p>Observed board: Building {fleet.board_audit.counts.building??0} · Validating {fleet.board_audit.counts.validating??0} · Review {fleet.board_audit.counts.needs_review??0} · Ready {fleet.board_audit.counts.ready??0}</p>
 <p>Latest observed transitions: {fleet.board_audit.transitions?.length??0} (sampled, not a complete event history)</p>
 {(fleet.board_audit.transitions??[]).slice(-3).reverse().map((v,i)=><p key={v.session_id+v.at+i} className="text-muted-foreground">{v.session_id}: {v.from} → {v.to} ({v.reason})</p>)}
 </div>:null}
 {fleet?.github_observed_at&&!fleet.github_observed_at.startsWith("0001-")?<p className="text-muted-foreground">GitHub snapshot: {new Date(fleet.github_observed_at).toLocaleTimeString()} — stale inventory never authorizes release.</p>:null}
 <p className="text-muted-foreground">Releases are delegated to the current eligible orchestrator for deduplicated assignment and provisioning. Demand is a candidate estimate, not a mandate to spawn.</p>
  {fleet?.approved_key?<p role="status">Release approved; awaiting eligible orchestrator delivery.</p>:null}
 {fleet?.last_release?<p role="status">{fleet.last_release}</p>:null}
  {fleet?.error?<p className="text-warning">{fleet.error}</p>:null}
 </div>:null}
 <div className="mt-4 flex flex-wrap items-center justify-between gap-2"><h3 className="text-xs font-semibold">{adoption ? "Existing issue assignments" : "Issue teams"}</h3>
    {adoption ? <Button size="sm" variant="secondary" type="button" disabled={busy||Boolean(error)||current.mode!=="RUNNING"||!current.workers.some(w=>w.state==="BLOCKED")} onClick={()=>void recover(current.workers.filter(w=>w.state==="BLOCKED").map(w=>w.id))}>Attempt all blocked</Button>:null}</div>
    {recovering?<p className="mt-1 text-xs" role="status">Attempting recovery: {recovering}</p>:null}
			<div className="mt-2 grid gap-2 lg:grid-cols-2">
				{current.issues.map((issue) => {
					const assigned = (issue.worker_ids ?? []).map((id) => workersById.get(id)).filter((worker): worker is CampaignWorker => Boolean(worker));
					return <article key={issue.id} className="rounded-md border border-border bg-background p-2.5" data-testid={`campaign-issue-${issue.id}`}>
						<div className="flex items-baseline justify-between gap-2"><h4 className="text-xs font-semibold">{issue.id} · {issue.title}</h4><span className="text-[11px] text-muted-foreground">{issue.state}</span></div>
						{issue.steps?.length || issue.prs?.length ? <p className="mt-1 flex flex-wrap gap-x-2 text-[11px] text-muted-foreground">
							{issue.steps?.length ? <span>Steps: {issue.steps.map((number, index) => <span key={number}>{index ? ", " : ""}<a className="underline underline-offset-2 hover:text-foreground" href={`#campaign-step-${number}`}>#{number}</a></span>)}</span> : null}
							{issue.prs?.length ? <span>PRs: {issue.prs.map((pr) => `#${pr}`).join(", ")}</span> : null}
						</p> : null}
						<div className="mt-2 grid gap-1 sm:grid-cols-2">
							{adoption ? assigned.map((worker) => <div key={worker.id} className="col-span-full min-w-0 space-y-1 text-xs">
       <p>{worker.id} - {stateLabel(worker)}</p>
       {worker.detail?<p className="break-words text-muted-foreground">{worker.detail}</p>:null}
       {worker.last_recovery?<p className="break-words" role="status">{worker.last_recovery}</p>:null}
       <div className="flex flex-wrap gap-1">
        {worker.state==="BLOCKED"?<Button size="sm" variant="secondary" type="button" disabled={busy||Boolean(error)||current.mode!=="RUNNING"} onClick={()=>void recover([worker.id])}>Attempt recovery</Button>:null}
        {onOpenSession&&worker.session_id?<Button size="sm" variant="quiet" type="button" onClick={()=>onOpenSession(worker.session_id)}>Open session</Button>:null}
       </div>
       <details className="rounded border border-border p-1.5"><summary className="cursor-pointer">Diagnostics</summary>
        <p className="break-all">Session: {worker.session_id}</p><p className="break-all">Native thread: {worker.thread_id}</p>
        <p className="break-words">{worker.last_error||worker.detail||"No recovery error recorded."}</p>
        {worker.last_recovery?<p className="break-words">{worker.last_recovery}</p>:null}
       </details>
      </div>) : requiredRoles.map((role) => {
								const member = assigned.find((worker) => roleKey(worker.role) === role.key);
								return <div key={role.key} className="flex min-w-0 justify-between gap-2 rounded bg-surface px-2 py-1 text-[11px]">
									<span className="truncate">{role.label}</span>
									<span className={member ? "shrink-0 text-muted-foreground" : "shrink-0 text-warning"}>{member ? `${member.id} · ${stateLabel(member)}` : "Unassigned"}</span>
								</div>;
							})}
						</div>
						<details className="mt-2 rounded border border-border px-2 py-1.5 text-[11px]">
							<summary className="cursor-pointer font-medium">Issue details</summary>
							<p className="mt-2 break-words text-muted-foreground">{issue.objective}</p>
							{issue.acceptance_criteria?.length ? <div className="mt-2"><p className="font-medium">Acceptance criteria</p><ul className="mt-1 list-disc space-y-1 pl-4">{issue.acceptance_criteria.map((criterion, index) => <li key={`${index}-${criterion}`} className="break-words">{criterion}</li>)}</ul></div> : null}
							{issue.constraints?.length ? <div className="mt-2"><p className="font-medium">Constraints</p><ul className="mt-1 list-disc space-y-1 pl-4">{issue.constraints.map((constraint) => <li key={constraint} className="break-words">{constraint}</li>)}</ul></div> : null}
							{issue.owned_paths?.length ? <div className="mt-2"><p className="font-medium">Owned paths</p><ul className="mt-1 space-y-1 pl-4">{issue.owned_paths.map((path) => <li key={path} className="break-all font-mono">{path}</li>)}</ul></div> : null}
							{issue.role_objectives ? <div className="mt-2"><p className="font-medium">Role objectives</p><ul className="mt-1 space-y-1">{Object.entries(issue.role_objectives).map(([role, objective]) => <li key={role} className="break-words"><span className="font-medium">{role}:</span> {objective}</li>)}</ul></div> : null}
							{issue.block_reason ? <p className="mt-2 break-words text-warning">Blocked: {issue.block_reason}</p> : null}
							{issue.evidence?.length ? <p className="mt-2 break-words text-muted-foreground">Evidence: {issue.evidence.map(evidenceLabel).join(" · ")}</p> : null}
						</details>
					</article>;
				})}
			</div>

			{!adoption ? <><h3 className="mt-4 text-xs font-semibold">60-step acceptance progress</h3>
			<div className="mt-2 max-h-72 overflow-auto rounded-md border border-border" data-testid="campaign-steps">
				{(current.steps ?? []).map((step) => <div key={step.number} id={`campaign-step-${step.number}`} className="grid grid-cols-[2.5rem_1fr_auto] gap-2 border-b border-border px-2.5 py-2 text-xs last:border-b-0" data-step-number={step.number}>
					<span className="font-mono text-muted-foreground">{String(step.number).padStart(2, "0")}</span>
					<div className="min-w-0"><p className="font-medium">{step.objective}</p><p className="mt-0.5 text-muted-foreground">Observable: {step.observable}</p>
						{step.prs?.length ? <p className="mt-0.5 text-muted-foreground">PRs: {step.prs.map((pr) => `#${pr}`).join(", ")}</p> : null}
						{step.evidence?.length ? <p className="mt-0.5 break-words text-muted-foreground">Evidence: {step.evidence.map(evidenceLabel).join(" · ")}</p> : null}</div>
					<span className="h-fit rounded border border-border px-1.5 py-0.5 text-[10px]">{step.status}</span>
				</div>)}
			</div></> : <p className="mt-3 text-xs text-muted-foreground">Existing-fleet mode: verifies and preserves native goals. Only a pinned active goal may recover its original sleeping or exited thread; automatic nudges preserve blocked, paused, and completed goals. Explicit recovery can retry a blocked goal within the existing account and capacity policy. No fresh workers are dispatched. Capacity limit: {current.limits_unrestricted?"unrestricted (local)":current.max_concurrent_workers ?? "unknown"}.</p>}
			<div className="mt-3 border-t border-border pt-2">
				<h3 className="text-xs font-semibold">Worker roster</h3>
				<p className="mt-1 text-[11px] text-muted-foreground">Working agents are actively executing assigned tasks. Assigned standby agents are waiting; standby agents without an issue are available for queued work.</p>
				<div className="mt-2 flex flex-wrap gap-1.5">{current.workers.map((worker) => <span key={worker.id} className="rounded border border-border px-2 py-1 text-[11px]" title={[worker.last_error, worker.session_id, worker.thread_id].filter(Boolean).join(" · ")}>{worker.id} · {worker.role} · {stateLabel(worker)}</span>)}</div>
			</div>
   </div>
		</section>
	);
}

function Count({ label, count }: { label: string; count: number }) {
	return <div className="rounded-md border border-border bg-background px-2 py-1.5"><span className="text-muted-foreground">{label}</span><span className="float-right font-semibold tabular-nums">{count}</span></div>;
}

function CampaignStatusError({ error, onRetry }: { error: string | null; onRetry: () => void }) {
	return <section className="mx-3 my-3 rounded-lg border border-border bg-surface p-3" data-testid="campaign-panel-error"><p className="text-xs text-destructive" role="alert">Campaign status unavailable: {error}</p><Button className="mt-2" size="sm" variant="secondary" type="button" onClick={onRetry}>Retry status</Button></section>;
}
