import createClient from "openapi-fetch";
import type { paths } from "../../api/schema";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { postCampaignAction, setCampaignInterval, attemptCampaignRecovery } from "./campaign-panel-client";

const mocks = vi.hoisted(() => ({ GET: vi.fn(), POST: vi.fn() }));
vi.mock("./api-client", () => ({
	apiClient: { GET: mocks.GET, POST: mocks.POST },
	apiErrorMessage: (_error: unknown, fallback: string) => fallback,
}));

describe("campaign request serialization", () => {
	let requests: Request[];
	let fetchStub: (request: Request) => Promise<Response>;

	beforeEach(() => {
		requests = [];
		fetchStub = vi.fn(async (request: Request) => {
			requests.push(request.clone());
			return Response.json({ mode: "PAUSED" });
		});
		const client = createClient<paths>({ baseUrl: "http://127.0.0.1", fetch: fetchStub });
		mocks.GET.mockReset().mockImplementation((...args) => Reflect.apply(client.GET, client, args));
		mocks.POST.mockReset().mockImplementation((...args) => Reflect.apply(client.POST, client, args));
	});

	it("sends one JSON object for the interval and no body for a goal nudge", async () => {
		await setCampaignInterval("mj292-fresh", 10);
		await postCampaignAction("mj292-fresh", "nudge");

		expect(fetchStub).toHaveBeenCalledTimes(2);
		expect(requests[0].method).toBe("POST");
		expect(requests[0].url).toBe("http://127.0.0.1/api/v1/projects/mj292-fresh/campaign/interval");
		expect(requests[0].headers.get("content-type")).toContain("application/json");
		expect(await requests[0].text()).toBe('{"minutes":10}');
		expect(requests[1].url).toBe("http://127.0.0.1/api/v1/projects/mj292-fresh/campaign/nudge");
		expect(requests[1].body).toBeNull();
	});
 it("serializes an explicit recovery for exactly the selected worker",async()=>{
  await attemptCampaignRecovery("mjobs","mjobs-53");
  expect(requests[0].url).toBe("http://127.0.0.1/api/v1/projects/mjobs/campaign/recover");
  expect(await requests[0].json()).toEqual({worker_id:"mjobs-53"});
 });
});
