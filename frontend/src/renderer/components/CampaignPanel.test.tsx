import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { CampaignView } from "../lib/campaign-panel-client";
import { CampaignPanel } from "./CampaignPanel";

const mocks = vi.hoisted(() => ({ get: vi.fn(), action: vi.fn(), interval: vi.fn(), recover: vi.fn(), limits: vi.fn(), fleetMode: vi.fn(), release: vi.fn() }));
vi.mock("../lib/campaign-panel-client", () => ({
	getCampaign: mocks.get,
	postCampaignAction: mocks.action,
	setCampaignInterval: mocks.interval,
 attemptCampaignRecovery: mocks.recover,
 setCampaignLimits: mocks.limits,
 setFleetMode:mocks.fleetMode, releaseFleet:mocks.release,
}));

const view = (mode: CampaignView["mode"] = "PAUSED"): CampaignView => ({
	project_id: "mjobs",
	campaign_id: "mjreq292-fresh",
	plan_sha256: "fixture-plan-hash",
	mode,
	revision: mode === "PAUSED" ? 0 : 1,
	ever_started: mode === "RUNNING",
	nudge_interval_minutes: 0,
	updated_at: "2026-12-01T00:00:00Z",
	last_nudge_report: { at: "0001-01-01T00:00:00Z", changed: 0, preserved: 0, unavailable: 0, results: [] },
	issues: [{ id: "MJ-REQ-292", title: "Connected acceptance journey", objective: "Long issue objective with implementation paths", state: "ACTIVE", worker_ids: ["scope", "build", "test", "review"], steps: [60], owned_paths: ["src/long/path/to/file.ts"], acceptance_criteria: ["Long observable criterion"] }],
	workers: [
		{ id: "scope", role: "scope_pr", issue_id: "MJ-REQ-292", state: "WORKING", session_id: "session-scope", thread_id: "thread-scope" },
		{ id: "build", role: "implementation", issue_id: "MJ-REQ-292", state: "WORKING", session_id: "session-build", thread_id: "thread-build" },
		{ id: "test", role: "test_evidence", issue_id: "MJ-REQ-292", state: "STANDBY", session_id: "session-test", thread_id: "thread-test" },
		{ id: "review", role: "independent_review", issue_id: "MJ-REQ-292", state: "STANDBY", session_id: "session-review", thread_id: "thread-review" },
	],
	steps: [{ number: 60, objective: "Verify the final outcome", observable: "Receipt is present", status: "NOT_RUN", prs: [1093], evidence: [] }],
	shortfall: { active_target: 40, working: 2, blocked: 0, standby: 2, unfilled: 38, reason: "Awaiting owner start" },
});

beforeEach(() => {
	mocks.get.mockReset().mockResolvedValue(view());
	mocks.action.mockReset().mockResolvedValue(view("RUNNING"));
	mocks.interval.mockReset().mockImplementation((_id, minutes) => Promise.resolve({ ...view("RUNNING"), nudge_interval_minutes: minutes }));
});

describe("CampaignPanel", () => {
 it("shows existing-fleet mode without legacy team roles or acceptance steps",async()=>{
  mocks.get.mockResolvedValue({...view(),adopt_existing:true,max_concurrent_workers:8,steps:[],workers:[{id:"existing-owner",role:"existing",issue_id:"MJ-REQ-292",state:"WORKING",session_id:"s",thread_id:"t"}],issues:[{...view().issues[0],worker_ids:["existing-owner"]}]});
  render(<CampaignPanel projectId="mjobs"/>);
  expect(await screen.findByText("mjobs existing-fleet campaign")).toBeInTheDocument();
  expect(screen.getByText("Existing issue assignments")).toBeInTheDocument();
  expect(screen.queryByText("60-step acceptance progress")).not.toBeInTheDocument();
  expect(screen.getByRole("button",{name:"Nudge goals"})).toBeDisabled();
 });

	it("does not render for an unconfigured project response", async () => {
		mocks.get.mockResolvedValue(null);
		const { container } = render(<CampaignPanel projectId="other-project" />);
		await waitFor(() => expect(mocks.get).toHaveBeenCalledOnce());
		expect(container).toBeEmptyDOMElement();
	});

	it("shows the standby distinction, team roles, steps, and current shortfall", async () => {
		render(<CampaignPanel projectId="mjobs" />);
		expect(await screen.findByText("MJ-REQ-292 campaign")).toBeInTheDocument();
		expect(screen.getByText("Active target gap").parentElement).toHaveTextContent("38");
		expect(within(screen.getByTestId("campaign-issue-MJ-REQ-292")).getByText(/test.*Assigned.*standby/)).toBeInTheDocument();
		expect(screen.getByText("Independent review")).toBeInTheDocument();
		expect(screen.getByRole("link", { name: "#60" })).toHaveAttribute("href", "#campaign-step-60");
		const issue = within(screen.getByTestId("campaign-issue-MJ-REQ-292"));
		const details = issue.getByText("Issue details").closest("details");
		expect(details).not.toHaveAttribute("open");
		expect(issue.getByText("Long issue objective with implementation paths")).toBeInTheDocument();
		expect(screen.getByText("Verify the final outcome")).toBeInTheDocument();
		expect(screen.getByText("PRs: #1093")).toBeInTheDocument();
	});

	it("only changes the displayed mode after the manual Start response", async () => {
		let finish: ((result: CampaignView) => void) | undefined;
		mocks.action.mockImplementation(() => new Promise((resolve) => { finish = resolve; }));
		render(<CampaignPanel projectId="mjobs" />);
		const start = await screen.findByRole("button", { name: "Start campaign" });
		fireEvent.click(start);
		expect(mocks.action).toHaveBeenCalledWith("mjobs", "start");
		expect(screen.getByText("PAUSED")).toBeInTheDocument();
		finish?.(view("RUNNING"));
		await waitFor(() => expect(screen.getByText("RUNNING")).toBeInTheDocument());
		expect(screen.getByRole("button", { name: "Pause campaign" })).toBeInTheDocument();
	});

	it("ignores a status poll that started before a manual action", async () => {
		vi.useFakeTimers();
		let releasePoll!: (result: CampaignView) => void;
		mocks.get.mockReset()
			.mockResolvedValueOnce(view())
			.mockImplementationOnce(() => new Promise<CampaignView>((resolve) => { releasePoll = resolve; }));
		mocks.action.mockResolvedValue(view("RUNNING"));
		try {
			render(<CampaignPanel projectId="mjobs" />);
			await act(async () => { await Promise.resolve(); });
			await act(async () => { await vi.advanceTimersByTimeAsync(5000); });
			expect(mocks.get).toHaveBeenCalledTimes(2);
			await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Start campaign" })); await Promise.resolve(); });
			expect(screen.getByText("RUNNING")).toBeInTheDocument();
			await act(async () => { releasePoll(view()); await Promise.resolve(); });
			expect(screen.getByText("RUNNING")).toBeInTheDocument();
		} finally {
			vi.useRealTimers();
		}
	});

	it("offers interval selection only while running and sends the chosen native value", async () => {
		mocks.get.mockResolvedValue(view("RUNNING"));
		render(<CampaignPanel projectId="mjobs" />);
		const interval = await screen.findByLabelText("Goal nudge interval");
		expect(interval).toBeEnabled();
		fireEvent.change(interval, { target: { value: "10" } });
		await waitFor(() => expect(mocks.interval).toHaveBeenCalledWith("mjobs", 10));
	});
});

it("collapses the scrollable campaign and performs guarded worker retry and navigation", async () => {
 const v={...view("RUNNING"),adopt_existing:true,max_concurrent_workers:8,workers:[{id:"w",role:"existing",issue_id:"MJ-REQ-292",state:"BLOCKED" as const,session_id:"s",thread_id:"t",detail:"native goal blocked"}],issues:[{...view().issues[0],worker_ids:["w"]}]};
 mocks.get.mockResolvedValue(v);
 mocks.recover.mockReset().mockResolvedValue({...v,workers:[{...v.workers[0],last_recovery:"Held: capacity reached"}]});
 const open=vi.fn();render(<CampaignPanel projectId="mjobs" onOpenSession={open}/>);
 await screen.findByRole("button",{name:"Attempt recovery"});
 expect(screen.getByTestId("campaign-panel")).toHaveClass("overflow-y-auto");
 fireEvent.click(screen.getByRole("button",{name:"Collapse campaign"}));
 expect(screen.queryByRole("button",{name:"Attempt recovery"})).not.toBeInTheDocument();
 fireEvent.click(screen.getByRole("button",{name:"Expand campaign"}));
 fireEvent.click(screen.getByRole("button",{name:"Open session"}));expect(open).toHaveBeenCalledWith("s");
 fireEvent.click(screen.getByRole("button",{name:"Attempt recovery"}));
 await waitFor(()=>expect(mocks.recover).toHaveBeenCalledWith("mjobs","w"));
 await waitFor(()=>expect(screen.getAllByText("Held: capacity reached").length).toBeGreaterThan(0));
});

it("bulk retry stops on the backend capacity hold",async()=>{
 const a={id:"a",role:"existing",issue_id:"MJ-REQ-292",state:"BLOCKED" as const,session_id:"a",thread_id:"a"};
 const b={...a,id:"b",session_id:"b",thread_id:"b"};
 const v={...view("RUNNING"),adopt_existing:true,workers:[a,b],issues:[{...view().issues[0],worker_ids:["a","b"]}]};
 mocks.get.mockResolvedValue(v);
 mocks.recover.mockReset().mockResolvedValue({...v,workers:[{...a,last_recovery:"Held: MJobs worker admission capacity reached"},b]});
 render(<CampaignPanel projectId="mjobs"/>);
 fireEvent.click(await screen.findByRole("button",{name:"Attempt all blocked"}));
 await waitFor(()=>expect(screen.getAllByText("Held: MJobs worker admission capacity reached").length).toBeGreaterThan(0));
 expect(mocks.recover).toHaveBeenCalledTimes(1);
 expect(mocks.recover).toHaveBeenCalledWith("mjobs","a");
});

it("requires confirmation and shows the server-confirmed local limits state",async()=>{
 const v={...view("RUNNING"),adopt_existing:true,limits_unrestricted:false};
 mocks.get.mockResolvedValue(v);
 mocks.limits.mockReset().mockResolvedValue({...v,limits_unrestricted:true});
 const confirm=vi.spyOn(window,"confirm").mockReturnValue(false);
 render(<CampaignPanel projectId="mjobs"/>);
 fireEvent.click(await screen.findByRole("button",{name:"Unrestrict local limits"}));
 expect(mocks.limits).not.toHaveBeenCalled();
 confirm.mockReturnValue(true);
 fireEvent.click(screen.getByRole("button",{name:"Unrestrict local limits"}));
 await screen.findByRole("button",{name:"Restore local limits"});
 expect(mocks.limits).toHaveBeenCalledWith("mjobs",true);
 confirm.mockRestore();
});
