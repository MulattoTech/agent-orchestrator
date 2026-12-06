import type { components } from "../../api/schema";
import { apiClient, apiErrorMessage } from "./api-client";

export type CampaignView = Omit<components["schemas"]["CampaignStatus"], "issues" | "workers"> & {
	adopt_existing?: boolean;
 limits_unrestricted?: boolean;
 workers: CampaignWorker[];
	max_concurrent_workers?: number;
	issues: Array<components["schemas"]["CampaignIssue"] & {
		constraints?: string[];
		owned_paths?: string[];
		prs?: number[];
		role_objectives?: Record<string, string>;
	}>;
};
export type CampaignWorker = components["schemas"]["CampaignWorker"] & { last_recovery?: string; detail?: string };
export type CampaignStep = components["schemas"]["CampaignStep"];
export type CampaignEvidence = components["schemas"]["CampaignEvidence"];
export type CampaignMode = CampaignView["mode"];

type CampaignResponse = { data?: CampaignView; error?: unknown; response: Response };

function readCampaignResponse(result: CampaignResponse): CampaignView | null {
	if (result.response.status === 404) return null;
	if (!result.response.ok || result.error) {
		throw new Error(apiErrorMessage(result.error, `Campaign request failed (${result.response.status})`));
	}
	return result.data ?? null;
}

export async function getCampaign(projectId: string): Promise<CampaignView | null> {
	return readCampaignResponse(await apiClient.GET("/api/v1/projects/{id}/campaign", {
		params: { path: { id: projectId } },
	}));
}

export async function postCampaignAction(
	projectId: string,
	action: "nudge" | "start" | "pause" | "resume",
): Promise<CampaignView | null> {
	const params = { path: { id: projectId } };
	switch (action) {
		case "nudge":
			return readCampaignResponse(await apiClient.POST("/api/v1/projects/{id}/campaign/nudge", { params }));
		case "start":
			return readCampaignResponse(await apiClient.POST("/api/v1/projects/{id}/campaign/start", { params }));
		case "pause":
			return readCampaignResponse(await apiClient.POST("/api/v1/projects/{id}/campaign/pause", { params }));
		case "resume":
			return readCampaignResponse(await apiClient.POST("/api/v1/projects/{id}/campaign/resume", { params }));
	}
}

export async function setCampaignInterval(projectId: string, minutes: 0 | 5 | 10 | 15): Promise<CampaignView | null> {
	return readCampaignResponse(await apiClient.POST("/api/v1/projects/{id}/campaign/interval", {
		params: { path: { id: projectId } },
		body: { minutes },
	}));
}

export async function attemptCampaignRecovery(projectId: string, workerId: string): Promise<CampaignView> {
 const view = readCampaignResponse(await apiClient.POST("/api/v1/projects/{id}/campaign/recover", {
  params:{path:{id:projectId}}, body:{worker_id:workerId}
 }));
 if(!view) throw new Error("Campaign is not configured.");
 return view;
}

export async function setCampaignLimits(projectId:string,unrestricted:boolean):Promise<CampaignView>{
 const view=readCampaignResponse(await apiClient.POST("/api/v1/projects/{id}/campaign/limits",{params:{path:{id:projectId}},body:{unrestricted}}));
 if(!view) throw new Error("Campaign is not configured.");
 return view;
}

export async function setFleetMode(projectId:string,mode:"automatic"|"approval"|"off"):Promise<CampaignView>{
 const view=readCampaignResponse(await apiClient.POST("/api/v1/projects/{id}/campaign/fleet-mode",{params:{path:{id:projectId}},body:{mode}}));
 if(!view)throw new Error("Campaign not configured.");return view;
}
export async function releaseFleet(projectId:string):Promise<CampaignView>{
 const view=readCampaignResponse(await apiClient.POST("/api/v1/projects/{id}/campaign/release-workers",{params:{path:{id:projectId}}}));
 if(!view)throw new Error("Campaign not configured.");return view;
}
