import { client } from "./generated/client.gen";
import {
  getProjectEnvironment, updateProjectEnvironment,
  getProjectChecks, updateProjectChecks, suggestProjectChecks,
  listCapsuleCheckRuns, createCapsuleCheckRun, getCheckRun, cancelCheckRun, setCapsuleCheckAutoRework,
  getCapsuleRemoteCi,
  listRoutines, listProjectRoutines, createProjectRoutine, getRoutine, updateRoutine, deleteRoutine,
  runRoutine, listRoutineFires, getReportedModels,
  getProjectHarnessSetup, setProjectHarnessSetup,
  listProviderConnections, createProviderConnection, updateProviderConnection, deleteProviderConnection, listEndpointModels, getProjectProviderConnection, grantProjectProviderConnection,
  startChatGptSignIn, getChatGptSignIn, completeChatGptSignIn,
  startGrokSignIn, getGrokSignIn, cancelGrokSignIn,
  startCursorSignIn, getCursorSignIn, cancelCursorSignIn,
  startAntigravitySignIn, getAntigravitySignIn, cancelAntigravitySignIn, sendAntigravitySignInCode,
  getHarnessSetupContents, listHarnessSetups, mutateHarnessSetup, listHarnessSetupRevisions, previewHarnessSetup, importHarnessSetup,
  getProfile, updateProfile, getCapsuleProfileDiagnostic, updateCapsuleProfile,
  getGitHubConnection, checkGitHubConnection, getHostGitHubLogin, useHostGitHubLogin,
  connectGitHubToken, beginGitHubDevice, pollGitHubDevice, cancelGitHubDevice,
  disconnectGitHub, searchGitHubRepos,
  listGitHubApps, beginGitHubAppSetup, deleteGitHubApp, syncGitHubAppInstallations, getGitHubAppAccess,
  archiveThread,
  pinThread,
  unpinThread,
  makeThreadLead,
  beginClaudeLogin,
  completeClaudeLogin,
  getClaudeLogin,
  cancelRun,
  cancelThread,
  createBrowserSession,
  getAuthenticationMode,
  claimInstallation,
  getCurrentMember,
  signOut,
  listSessions,
  revokeSession,
  listPersonalAccessTokens,
  listMembers,
  disableMember,
  enableMember,
  setMemberRole,
  revokeMemberCredentials,
  mintPersonalAccessToken,
  revokePersonalAccessToken,
  createCapsule,
  createCapsuleDelivery,
  createCapsulePreviewTicket,
  createProject,
  createProjectThread,
  createRunAttachTicket,
  createShellAttachTicket,
  createThread,
  deleteCapsule,
  deleteProject as deleteProjectOperation,
  deleteSecret as deleteSecretOperation,
  deleteThread,
  getCapabilities,
  getCapsule,
  getCapsuleGitDiff,
  getCapsuleGitStatus,
  getProject,
  patchProject,
  inspectCapsuleDelivery,
  getDelivery,
  listCapsuleDeliveries,
  approveDelivery as postApproveDelivery,
  rejectDelivery as postRejectDelivery,
  getMoment,
  getRun,
  getThread,
  getTimeline,
  listCapsules,
  listCapsulePreviewPorts,
  listCapsuleFiles,
  listMoments,
  listProjects,
  listRunEvents,
  listRuns,
  listHarnessProfiles,
  listThreadBlocks,
  listThreads,
  putSecret,
  pauseCapsule,
  upgradeCapsule,
  resumeCapsule, retryCapsule, getProjectThreadIntent,
  resumeThread,
  sealCapsule,
  sendThreadMessage,
  startRun,
  startThread,
  respondThread,
  setThreadModel,
  setThreadEffort,
  readCapsuleFile,
  getCoordinationGrant,
  listThreadLinks,
  revokeCoordinationGrant,
  removeSubagent,
  updateCoordinationGrant,
  listCoordinationRequests,
  approveCoordinationRequest,
  denyCoordinationRequest,
  getBoard,
  promoteCapsule,
  renameCapsule,
  listProjectNotes, getProjectNote, putProjectNote, deleteProjectNote, restoreProjectNote,
  listProjectNoteRevisions, shredProjectNotes,
  listWorkingNotes, getWorkingNote, putWorkingNote, deleteWorkingNote, restoreWorkingNote,
  listWorkingNoteRevisions, shredWorkingNotes, promoteWorkingNote,
  setProjectNotesDelivery, listProjectNoteProposals, listPendingNoteProposals,
  getNoteProposal, approveNoteProposal, rejectNoteProposal, getThreadNotes,
  getThreadWorkQueue, updateThreadWorkQueue, addWorkQueueItem, updateWorkQueueItem, reorderWorkQueue,
  listMcpServers, createMcpServer, getMcpServer, updateMcpServer, deleteMcpServer,
  probeMcpServer, stopMcpServer, stopAllMcpServers, listProjectMcpServers, putProjectMcpServers,
  beginMcpoAuth, completeMcpoAuth, disconnectMcpoAuth, setProjectLazyNpx,
  listProjectServices, createProjectService, updateProjectService, deleteProjectService,
  listCapsuleServices, resetCapsuleService,
  getProjectScreen, putProjectScreen, getCapsuleScreen, startCapsuleScreen, stopCapsuleScreen,
  createScreenTicket, captureCapsuleScreenshot, startCapsuleRecording, stopCapsuleRecording,
  listCapsuleMedia, deleteCapsuleMedia,
} from "./generated/sdk.gen";
import { projectHarnessImage } from "./harnessPacks";
import type {
  AuthenticationMode, Member, SessionPage,
  MintPersonalAccessTokenRequest, MintedPersonalAccessToken, PersonalAccessTokenPage,
  MemberPage,
} from "./generated/types.gen";
import type { Profile, UpdateProfileRequest, ProfileDiagnostic, EndpointModelList, ListEndpointModelsRequestWritable } from "./generated/types.gen";
import type { McpServer, McpServerPage, McpServerWrite, McpoAuthConnect, McpoAuthStart, ProjectMcpServer, ProjectMcpServerPage } from "./generated/types.gen";
import type { ProjectService, ProjectServicePage, CreateProjectServiceRequest, UpdateProjectServiceRequest, CapsuleService, CapsuleServicePage } from "./generated/types.gen";
import type { ProjectScreenSettings, PutProjectScreenRequest, ScreenStatus, CapsuleMediaArtifact, CapsuleMediaList } from "./generated/types.gen";
import type {
  CheckAutoReworkRequest, CheckRun, CheckRunPage, CheckRunRequest, CheckSuggestion,
  ProjectChecks, ProjectChecksUpdate, RemoteCi,
  WorkQueue, WorkQueueItem, UpdateWorkQueueRequest, AddWorkQueueItemRequest,
  UpdateWorkQueueItemRequest, ReorderWorkQueueRequest,
  Routine, RoutineList, RoutineFire, RoutineFirePage, CreateRoutineRequest, UpdateRoutineRequest,
  ReportedModels,
  GitHubConnection, HostGitHubLogin, GitHubDevice, GitHubDeviceStatus, GitHubRepoPage,
} from "./generated/types.gen";
import type { HarnessSetupUpload, HarnessSetupPreview, ImportHarnessSetupRequest, EnvironmentMutation, ProjectEnvironment,
  ProjectHarnessSetup,
  ClaudeLogin, ClaudeLoginRequest, ClaudeLoginStatus,
  ProviderConnection, ProviderConnectionPage, ProviderConnectionRequestWritable, ProjectProviderConnection, ChatGptSignIn, GrokSignIn, CursorSignIn, AntigravitySignIn,
  HarnessSetup, HarnessSetupPage, HarnessSetupRevisionPage, MutateHarnessSetupRequest,
  AttachTicket,
  BoardPage,
  Capabilities,
  Capsule,
  CapsuleRole,
  CapsulePage,
  CoordinationGrant,
  CoordinationPolicy,
  MakeThreadLeadResponse,
  CreateProjectRequest,
  HarnessImage,
  ErrorEnvelope,
  GitResult,
  HarnessProfilePage,
  Moment,
  MomentPage,
  Project,
  ProjectPage,
  ProjectThreadIntent,
  PreviewPortPage,
  PreviewTicket,
  Run,
  RunEventPage,
  Secret,
  RunPage,
  SealResult,
  TimelineView,
  ApproveDeliveryRequest,
  CreateDeliveryRequest,
  Delivery,
  DeliveryInspection,
  Thread,
  ThreadBlockPage,
  CoordinationRequest,
  CoordinationRequestPage,
  ThreadLink,
  ThreadLinkPage,
  ThreadMutationResult,
  ThreadPage,
  ThreadResponseRequest,
  WorkspaceFile,
  WorkspaceFilePage,
} from "./generated/types.gen";
import type { GitHubAppAccess, GitHubApps, GitHubAppSetup } from "./generated/types.gen";
import type {
  ApproveNoteProposalRequest, DeleteNoteRequest, NoteContent, NoteHistory, NoteList,
  NoteProposalList, NoteProposalReview, NoteProposalSummary, NotesDelivery, NotesDeliverySetting,
  NoteSummary, RestoreNoteRequest, ThreadNotes, WriteNoteRequest,
} from "./generated/types.gen";

export type BoardExpand = "attention" | "all" | "none";

const baseUrl =
  typeof window === "undefined" ? "http://127.0.0.1:8080" : window.location.origin;

client.setConfig({ baseUrl });

export class MeridianAPIError extends Error {
  readonly code: string;
  readonly status?: number;

  constructor(message: string, code = "request_failed", status?: number) {
    super(message);
    this.name = "MeridianAPIError";
    this.code = code;
    this.status = status;
  }
}

export function normalizeAPIError(value: unknown): MeridianAPIError {
  if (value instanceof MeridianAPIError) return value;
  if (value instanceof DOMException && value.name === "AbortError") {
    return new MeridianAPIError("Request cancelled", "cancelled");
  }
  if (typeof value === "object" && value !== null && "error" in value) {
    const envelope = value as ErrorEnvelope;
    if (envelope.error?.message) {
      const status =
        envelope.error.code === "transcript_locked"
          ? 423
          : envelope.error.code === "transcript_corrupt" ||
              envelope.error.code === "conflict"
            ? 409
            : envelope.error.code === "unsupported" ||
                envelope.error.code === "illegal_transition"
              ? 422
              : envelope.error.code === "not_found"
                ? 404
                : envelope.error.code === "unauthorized"
                  ? 401
                : undefined;
      return new MeridianAPIError(envelope.error.message, envelope.error.code, status);
    }
  }
  if (value instanceof TypeError) {
    return new MeridianAPIError(
      navigator.onLine ? "Unable to reach Meridian" : "You are offline",
      "network_error",
    );
  }
  return new MeridianAPIError("The request could not be completed");
}

// With throwOnError the SDK throws only the parsed response body. Preserve
// the actual status before that happens, including for non-JSON responses
// and error codes not in the fallback mapping above.
client.interceptors.error.use((error, response) => {
  if (!response || response.ok) return error;
  const normalized = normalizeAPIError(error);
  return new MeridianAPIError(normalized.message, normalized.code, response.status);
});

async function call<T>(
  operation: Promise<{ data: T; response: Response }>,
): Promise<T> {
  try {
    const result = await operation;
    if (result.response?.status !== 204 && typeof result.data === "string") {
      throw new MeridianAPIError(
        "Unexpected response from Meridian",
        "invalid_response",
        result.response?.status,
      );
    }
    return result.data;
  } catch (error) {
    throw normalizeAPIError(error);
  }
}

const generatedOptions = (signal?: AbortSignal) =>
  ({ signal, throwOnError: true as const });

const idempotencyKey = () =>
  typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
    ? crypto.randomUUID()
    : `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;

const idempotencyHeaders = () => ({
  "Idempotency-Key": idempotencyKey(),
});

export type SendMessageOptions = {
  delivery?: "steer";
  signal?: AbortSignal;
  attachments?: { name: string; mediaType: string; data: string }[];
  idempotencyKey?: string;
};

// The daemon can commit a message before its delivery or HTTP response fails.
// Keep the request identity (not the message contents) for explicit replay.
export class ThreadMessageError extends MeridianAPIError {
  constructor(
    error: MeridianAPIError,
    readonly idempotencyKey: string,
    readonly expectedResourceVersion: number,
  ) {
    super(error.message, error.code, error.status);
  }
}

export const api = {
 projectHarnessSetup:(projectId:string,harness:string)=>call<ProjectHarnessSetup>(getProjectHarnessSetup({...generatedOptions(),path:{projectId,harness}})),
 setProjectHarnessSetup:(projectId:string,harness:string,setup:string)=>call<ProjectHarnessSetup>(setProjectHarnessSetup({...generatedOptions(),path:{projectId,harness},body:{setup}})),
 providerConnections:()=>call<ProviderConnectionPage>(listProviderConnections({...generatedOptions()})),
 beginClaudeLogin:(body:ClaudeLoginRequest)=>call<ClaudeLogin>(beginClaudeLogin({...generatedOptions(),body})),
 getClaudeLogin:(loginId:string)=>call<ClaudeLoginStatus>(getClaudeLogin({...generatedOptions(),path:{loginId}})),
 finishClaudeLogin:(loginId:string,code:string)=>call<ClaudeLoginStatus>(completeClaudeLogin({...generatedOptions(),path:{loginId},body:{code}})),
 saveProviderConnection:(body:ProviderConnectionRequestWritable,id?:string)=>call<ProviderConnection>(id ? updateProviderConnection({...generatedOptions(),path:{connectionId:id},body}) : createProviderConnection({...generatedOptions(),body})),
 deleteProviderConnection:(id:string)=>call<void>(deleteProviderConnection({...generatedOptions(),path:{connectionId:id}})),
 startChatGPTSignIn:(connectionId?:string)=>call<ChatGptSignIn>(startChatGptSignIn({...generatedOptions(),body:{...(connectionId?{connectionId}:{}),listen:true}})),
 chatGPTSignIn:(signInId:string,signal?:AbortSignal)=>call<ChatGptSignIn>(getChatGptSignIn({...generatedOptions(signal),path:{signInId}})),
 completeChatGPTSignIn:(signInId:string,callbackUrl:string)=>call<ChatGptSignIn>(completeChatGptSignIn({...generatedOptions(),path:{signInId},body:{callbackUrl}})),
 startGrokSignIn:(connectionId?:string)=>call<GrokSignIn>(startGrokSignIn({...generatedOptions(),body:{...(connectionId?{connectionId}:{}),surface:"ui"}})),
 grokSignIn:(signInId:string,signal?:AbortSignal)=>call<GrokSignIn>(getGrokSignIn({...generatedOptions(signal),path:{signInId}})),
 cancelGrokSignIn:(signInId:string)=>call<void>(cancelGrokSignIn({...generatedOptions(),path:{signInId}})),
 startCursorSignIn:(connectionId?:string)=>call<CursorSignIn>(startCursorSignIn({...generatedOptions(),body:connectionId?{connectionId}:{}})),
 cursorSignIn:(signInId:string,signal?:AbortSignal)=>call<CursorSignIn>(getCursorSignIn({...generatedOptions(signal),path:{signInId}})),
 cancelCursorSignIn:(signInId:string)=>call<void>(cancelCursorSignIn({...generatedOptions(),path:{signInId}})),
 startAntigravitySignIn:(connectionId?:string)=>call<AntigravitySignIn>(startAntigravitySignIn({...generatedOptions(),body:connectionId?{connectionId}:{}})),
 antigravitySignIn:(signInId:string,signal?:AbortSignal)=>call<AntigravitySignIn>(getAntigravitySignIn({...generatedOptions(signal),path:{signInId}})),
 cancelAntigravitySignIn:(signInId:string)=>call<void>(cancelAntigravitySignIn({...generatedOptions(),path:{signInId}})),
 sendAntigravitySignInCode:(signInId:string,code:string)=>call<AntigravitySignIn>(sendAntigravitySignInCode({...generatedOptions(),path:{signInId},body:{code}})),
 projectConnection:(projectId:string,harness:string)=>call<ProjectProviderConnection>(getProjectProviderConnection({...generatedOptions(),path:{projectId,harness}})),
 grantConnection:(projectId:string,harness:string,connectionId:string)=>call<ProjectProviderConnection>(grantProjectProviderConnection({...generatedOptions(),path:{projectId,harness},body:{connectionId}})),
 harnessSetups: () => call<HarnessSetupPage>(listHarnessSetups({...generatedOptions()})),
 harnessSetupContents: (setupId: string) => call<ImportHarnessSetupRequest>(getHarnessSetupContents({...generatedOptions(), path:{setupId}})),
 harnessSetupRevisions: (setupId: string) => call<HarnessSetupRevisionPage>(listHarnessSetupRevisions({...generatedOptions(), path:{setupId}})),
 mutateHarnessSetup: (setupId:string, body:MutateHarnessSetupRequest) => call<HarnessSetup>(mutateHarnessSetup({...generatedOptions(),path:{setupId},headers:idempotencyHeaders(),body})),
 // Workstation profile (ADR 0049). The page reads and edits only the caller's
 // own profile; imports come from `meridian import` or the desktop app.
 profile: () => call<Profile>(getProfile({...generatedOptions()})),
 updateProfile: (body:UpdateProfileRequest) => call<Profile>(updateProfile({...generatedOptions(),headers:idempotencyHeaders(),body})),
 capsuleProfileDiagnostic: (capsuleId:string) => call<ProfileDiagnostic>(getCapsuleProfileDiagnostic({...generatedOptions(),path:{capsuleId}})),
  updateCapsuleProfile: (capsuleId:string) => call<ProfileDiagnostic>(updateCapsuleProfile({...generatedOptions(),path:{capsuleId},headers:idempotencyHeaders()})),
  githubConnection: (signal?: AbortSignal) => call<GitHubConnection>(getGitHubConnection(generatedOptions(signal))),
  checkGitHubConnection: () => call<GitHubConnection>(checkGitHubConnection(generatedOptions())),
  hostGitHubLogin: (signal?: AbortSignal) => call<HostGitHubLogin>(getHostGitHubLogin(generatedOptions(signal))),
  useHostGitHub: (expectedResourceVersion: number) =>
    call<GitHubConnection>(useHostGitHubLogin({
      ...generatedOptions(),
      headers: idempotencyHeaders(),
      body: { expectedResourceVersion },
    })),
  beginGitHubDevice: (expectedResourceVersion: number) =>
    call<GitHubDevice>(beginGitHubDevice({ ...generatedOptions(), body: { expectedResourceVersion } })),
  pollGitHubDevice: (signal?: AbortSignal) => call<GitHubDeviceStatus>(pollGitHubDevice(generatedOptions(signal))),
  cancelGitHubDevice: () => call<void>(cancelGitHubDevice(generatedOptions())),
  disconnectGitHub: (expectedResourceVersion: number) =>
    call<GitHubConnection>(disconnectGitHub({
      ...generatedOptions(),
      headers: idempotencyHeaders(),
      body: { expectedResourceVersion },
    })),
  connectGitHubToken: (token: string, expectedResourceVersion: number) =>
    call<GitHubConnection>(connectGitHubToken({
      ...generatedOptions(),
      headers: idempotencyHeaders(),
      body: { token, expectedResourceVersion },
    })),
  searchGitHubRepos: (q: string, signal?: AbortSignal) =>
    call<GitHubRepoPage>(searchGitHubRepos({ ...generatedOptions(signal), query: { q } })),
  githubApps: (signal?: AbortSignal) => call<GitHubApps>(listGitHubApps(generatedOptions(signal))),
  beginGitHubAppSetup: (organization: string) =>
    call<GitHubAppSetup>(beginGitHubAppSetup({ ...generatedOptions(), body: { organization } })),
  deleteGitHubApp: (appId: string, expectedResourceVersion: number) =>
    call<void>(deleteGitHubApp({ ...generatedOptions(), path: { appId }, body: { expectedResourceVersion } })),
  syncGitHubAppInstallations: (appId: string) =>
    call<GitHubApps>(syncGitHubAppInstallations({ ...generatedOptions(), path: { appId } })),
  githubAppAccess: (projectId: string, signal?: AbortSignal) =>
    call<GitHubAppAccess>(getGitHubAppAccess({ ...generatedOptions(signal), query: { projectId } })),
  baseUrl,
  authenticateBrowser: (token: string, signal?: AbortSignal) =>
    call<void>(
      createBrowserSession({
        ...generatedOptions(signal),
        auth: token,
      }),
    ),
  authenticationMode: (signal?: AbortSignal) =>
    call<AuthenticationMode>(getAuthenticationMode(generatedOptions(signal))),
  // The claim needs the installation token itself, never the browser
  // cookie, plus the claim cookie the OIDC callback set (ADR 0046).
  claimInstallation: (token: string) =>
    call<void>(claimInstallation({ ...generatedOptions(), auth: token })),
  currentMember: (signal?: AbortSignal) =>
    call<Member>(getCurrentMember(generatedOptions(signal))),
  sessions: (signal?: AbortSignal) =>
    call<SessionPage>(listSessions(generatedOptions(signal))),
  revokeSession: (sessionId: string) =>
    call<void>(revokeSession({ ...generatedOptions(), path: { sessionId } })),
  signOut: () => call<void>(signOut(generatedOptions())),
  members: (signal?: AbortSignal) => call<MemberPage>(listMembers(generatedOptions(signal))),
  disableMember: (userId: string) => call<void>(disableMember({ ...generatedOptions(), path: { userId } })),
  enableMember: (userId: string) => call<void>(enableMember({ ...generatedOptions(), path: { userId } })),
  setMemberRole: (userId: string, role: "member" | "admin") =>
    call<void>(setMemberRole({ ...generatedOptions(), path: { userId }, body: { role } })),
  revokeMemberCredentials: (userId: string) =>
    call<void>(revokeMemberCredentials({ ...generatedOptions(), path: { userId } })),
  personalAccessTokens: (signal?: AbortSignal) =>
    call<PersonalAccessTokenPage>(listPersonalAccessTokens(generatedOptions(signal))),
  mintPersonalAccessToken: (body: MintPersonalAccessTokenRequest) =>
    call<MintedPersonalAccessToken>(mintPersonalAccessToken({ ...generatedOptions(), body })),
  revokePersonalAccessToken: (tokenId: string) =>
    call<void>(revokePersonalAccessToken({ ...generatedOptions(), path: { tokenId } })),
  capabilities: (signal?: AbortSignal) =>
    call<Capabilities>(getCapabilities(generatedOptions(signal))),
  projects: (signal?: AbortSignal) =>
    call<ProjectPage>(
      listProjects({ ...generatedOptions(signal), query: { limit: 100 } }),
    ),
  createProject: (request: CreateProjectRequest, signal?: AbortSignal) =>
    call<Project>(
      createProject({
        ...generatedOptions(signal),
        headers: idempotencyHeaders(),
        body: request,
      }),
    ),
  // GitHub HTTPS clone credential. The token is the password and is never returned.
  putGitHTTPSSecret: (name: string, token: string) =>
    call<Secret>(
      putSecret({
        ...generatedOptions(),
        path: { secretName: name },
        headers: idempotencyHeaders(),
        body: {
          purpose: "git_https",
          username: "x-access-token",
          password: token,
        },
      }),
    ),
  deleteSecret: (name: string, expectedResourceVersion: number) =>
    call<Secret>(
      deleteSecretOperation({
        ...generatedOptions(),
        path: { secretName: name },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion },
      }),
    ),
  deleteProject: (project: Project) =>
    call<Project>(
      deleteProjectOperation({
        ...generatedOptions(),
        path: { projectId: project.id },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion: project.resourceVersion },
      }),
    ),
  // Adds one installation-known harness pack to the Project allowlist,
  // replacing a pack of the same name, against the current resource version.
  applyProjectHarness: async (projectId: string, pack: HarnessImage) => {
    const current = await call<Project>(
      getProject({ ...generatedOptions(), path: { projectId } }),
    );
    const images = (current.harnessImages ?? []).filter(
      (item) => item.name !== pack.name,
    );
    return call<Project>(
      patchProject({
        ...generatedOptions(),
        path: { projectId },
        body: {
          expectedResourceVersion: current.resourceVersion,
          harnessImages: [...images, projectHarnessImage(pack)],
        },
      }),
    );
  },
  capsules: (projectId: string, signal?: AbortSignal, role?: CapsuleRole) =>
    call<CapsulePage>(
      listCapsules({
        ...generatedOptions(signal),
        path: { projectId },
        query: role ? { limit: 100, role } : { limit: 100 },
      }),
    ),
  promoteCapsule: (capsule: Capsule, detach: boolean) =>
    call<Capsule>(
      promoteCapsule({
        ...generatedOptions(),
        path: { capsuleId: capsule.id },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion: capsule.resourceVersion, detach },
      }),
    ),
  renameCapsule: (capsuleId: string, name: string, expectedResourceVersion: number) =>
    call<Capsule>(
      renameCapsule({
        ...generatedOptions(),
        path: { capsuleId },
        headers: idempotencyHeaders(),
        body: { name, expectedResourceVersion },
      }),
    ),
  createCapsule: (
    projectId: string,
    name: string,
    harness: string,
    signal?: AbortSignal,
    setup?: string,
    mcpServerIds?: string[],
    serviceNames?: string[],
  ) =>
    call<Capsule>(
      createCapsule({
        ...generatedOptions(signal),
        path: { projectId },
        headers: idempotencyHeaders(),
        body: {
          name,
          harness,
          ...(setup ? {setup} : {}),
          ...(mcpServerIds ? { mcpServerIds } : {}),
          ...(serviceNames ? { serviceNames } : {}),
        },
      }),
    ),
  createProjectThread: (
    projectId: string,
    harness: string,
    // An empty prompt starts the harness idle, before its first turn.
    prompt = "",
    name?: string,
    coordination?: CoordinationPolicy,
    signal?: AbortSignal,
    // Sent only when the operator's choice differs from the Project's
    // notesDelivery default (ADR 0060 section 4); absent follows the Project.
    includeProjectNotes?: boolean,
    mcpServerIds?: string[],
    serviceNames?: string[],
  ) =>
    call<ProjectThreadIntent>(
      createProjectThread({
        ...generatedOptions(signal),
        path: { projectId },
        headers: idempotencyHeaders(),
        body: {
          harness,
          ...(prompt ? { prompt } : {}),
          ...(name ? { name } : {}),
          ...(coordination ? { coordination } : {}),
          ...(includeProjectNotes === undefined ? {} : { includeProjectNotes }),
          ...(mcpServerIds ? { mcpServerIds } : {}),
          ...(serviceNames ? { serviceNames } : {}),
        },
      }),
    ),
  projectServices: (projectId: string, signal?: AbortSignal) =>
    call<ProjectServicePage>(listProjectServices({ ...generatedOptions(signal), path: { projectId } })),
  createProjectService: (projectId: string, body: CreateProjectServiceRequest) =>
    call<ProjectService>(createProjectService({ ...generatedOptions(), path: { projectId }, body })),
  updateProjectService: (projectId: string, serviceId: string, body: UpdateProjectServiceRequest) =>
    call<ProjectService>(updateProjectService({ ...generatedOptions(), path: { projectId, serviceId }, body })),
  deleteProjectService: (projectId: string, serviceId: string, expectedResourceVersion?: number) =>
    call<void>(deleteProjectService({
      ...generatedOptions(),
      path: { projectId, serviceId },
      ...(expectedResourceVersion ? { body: { expectedResourceVersion } } : {}),
    })),
  capsuleServices: (capsuleId: string, signal?: AbortSignal) =>
    call<CapsuleServicePage>(listCapsuleServices({ ...generatedOptions(signal), path: { capsuleId } })),
  resetCapsuleService: (capsuleId: string, name: string) =>
    call<CapsuleService>(resetCapsuleService({ ...generatedOptions(), path: { capsuleId, name } })),
  mcpServers: (signal?: AbortSignal) =>
    call<McpServerPage>(listMcpServers({ ...generatedOptions(signal) })),
  mcpServer: (serverId: string, signal?: AbortSignal) =>
    call<McpServer>(getMcpServer({ ...generatedOptions(signal), path: { serverId } })),
  createMcpServer: (body: McpServerWrite) =>
    call<McpServer>(createMcpServer({ ...generatedOptions(), body })),
  updateMcpServer: (serverId: string, body: McpServerWrite) =>
    call<McpServer>(updateMcpServer({ ...generatedOptions(), path: { serverId }, body })),
  deleteMcpServer: (serverId: string, expectedResourceVersion: number) =>
    call<void>(deleteMcpServer({ ...generatedOptions(), path: { serverId }, body: { expectedResourceVersion } })),
  probeMcpServer: (serverId: string, expectedResourceVersion: number, refreshDigest = false) =>
    call<McpServer>(probeMcpServer({ ...generatedOptions(), path: { serverId }, body: { expectedResourceVersion, refreshDigest } })),
  stopMcpServer: (serverId: string) =>
    call<void>(stopMcpServer({ ...generatedOptions(), path: { serverId } })),
  stopAllMcpServers: () => call<void>(stopAllMcpServers({ ...generatedOptions() })),
  projectMcpServers: (projectId: string, signal?: AbortSignal) =>
    call<ProjectMcpServerPage>(listProjectMcpServers({ ...generatedOptions(signal), path: { projectId } })),
  putProjectMcpServers: (projectId: string, items: ProjectMcpServer[]) =>
    call<ProjectMcpServerPage>(putProjectMcpServers({ ...generatedOptions(), path: { projectId }, body: { items } })),
  beginMcpOAuth: (serverId: string, body: McpoAuthConnect) =>
    call<McpoAuthStart>(beginMcpoAuth({ ...generatedOptions(), path: { serverId }, body })),
  completeMcpOAuth: (serverId: string, loginId: string, code: string) =>
    call<McpServer>(completeMcpoAuth({ ...generatedOptions(), path: { serverId }, body: { loginId, code } })),
  disconnectMcpOAuth: (serverId: string, expectedResourceVersion: number) =>
    call<McpServer>(disconnectMcpoAuth({ ...generatedOptions(), path: { serverId }, body: { expectedResourceVersion } })),
  project: (projectId: string, signal?: AbortSignal) =>
    call<Project>(getProject({ ...generatedOptions(signal), path: { projectId } })),
  setProjectLazyNpx: (projectId: string, enabled: boolean, expectedResourceVersion: number) =>
    call<Project>(setProjectLazyNpx({ ...generatedOptions(), path: { projectId }, body: { enabled, expectedResourceVersion } })),
  board: async (expand: BoardExpand, signal?: AbortSignal): Promise<BoardPage> => {
    const read = (cursor?: string) =>
      call<BoardPage>(getBoard({ ...generatedOptions(signal), query: { expand, cursor } }));
    let page = await read();
    if (!page.nextCursor) return page;

    // A whole page may fold under leads on another page. Only the cursor,
    // never the visible row count, tells us whether to keep going.
    const cursors = new Set<string>();
    const rows = new Map(page.items.map((item) => [item.capsule.id, item]));
    while (page.nextCursor) {
      if (cursors.has(page.nextCursor)) {
        throw new MeridianAPIError("Board cursor did not advance", "invalid_cursor");
      }
      cursors.add(page.nextCursor);
      page = await read(page.nextCursor);
      for (const item of page.items) rows.set(item.capsule.id, item);
    }
    const order = ["needs_you", "working", "pr_open", "ready_for_review", "idle", "paused", "sealed"];
    const items = [...rows.values()].sort((a, b) =>
      order.indexOf(a.status) - order.indexOf(b.status) ||
      (Date.parse(a.since) - Date.parse(b.since)) * (a.status === "needs_you" ? 1 : -1),
    );
    return { items, truncated: page.truncated };
  },
  threadLinks: (threadId: string, signal?: AbortSignal) =>
    call<ThreadLinkPage>(
      listThreadLinks({ ...generatedOptions(signal), path: { threadId } }),
    ),
  coordinationGrant: (grantId: string, signal?: AbortSignal) =>
    call<CoordinationGrant>(
      getCoordinationGrant({ ...generatedOptions(signal), path: { grantId } }),
    ),
  revokeCoordinationGrant: (grant: CoordinationGrant) =>
    call<CoordinationGrant>(
      revokeCoordinationGrant({
        ...generatedOptions(),
        path: { grantId: grant.id },
        headers: idempotencyHeaders(),
        body: {
          expectedResourceVersion: grant.resourceVersion,
          cancelDescendants: true,
        },
      }),
    ),
  // Stops one subagent and deletes its Capsule; the lead's grant is untouched.
  removeSubagent: (link: ThreadLink) =>
    call<ThreadLink>(
      removeSubagent({
        ...generatedOptions(),
        path: { linkId: link.id },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion: link.resourceVersion },
      }),
    ),
  updateCoordinationGrant: (
    grant: CoordinationGrant,
    body: {
      spawnApproval?: "auto" | "operator";
      maxLiveCapsules?: number;
      archiveAfterSeconds?: number;
      unattendedLimitSeconds?: number;
      allowedHarnesses?: string[];
      workerModel?: {
        mode: "match" | "custom";
        harness?: string;
        model?: string;
      };
    },
  ) =>
    call<CoordinationGrant>(
      updateCoordinationGrant({
        ...generatedOptions(),
        path: { grantId: grant.id },
        headers: idempotencyHeaders(),
        body: {
          expectedResourceVersion: grant.resourceVersion,
          ...body,
        },
      }),
    ),
  coordinationRequests: (signal?: AbortSignal) =>
    call<CoordinationRequestPage>(
      listCoordinationRequests({
        ...generatedOptions(signal),
        query: { state: "pending_approval" },
      }),
    ),
  approveCoordinationRequest: (request: CoordinationRequest) =>
    call<CoordinationRequest>(
      approveCoordinationRequest({
        ...generatedOptions(),
        path: { requestId: request.id },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion: request.resourceVersion },
      }),
    ),
  denyCoordinationRequest: (request: CoordinationRequest) =>
    call<CoordinationRequest>(
      denyCoordinationRequest({
        ...generatedOptions(),
        path: { requestId: request.id },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion: request.resourceVersion },
      }),
    ),
  previewHarnessSetup: (body: HarnessSetupUpload) => call<HarnessSetupPreview>(previewHarnessSetup({...generatedOptions(), body})),
  importHarnessSetup: (body: ImportHarnessSetupRequest, key?: string) => call<HarnessSetup>(importHarnessSetup({...generatedOptions(), headers: key ? {"Idempotency-Key":key} : idempotencyHeaders(), body})),
  projectEnvironment: (projectId: string, signal?: AbortSignal) => call<ProjectEnvironment>(getProjectEnvironment({...generatedOptions(signal), path: {projectId}})),
  updateProjectEnvironment: (projectId: string, body: EnvironmentMutation) => call<ProjectEnvironment>(updateProjectEnvironment({...generatedOptions(), path: {projectId}, headers: idempotencyHeaders(), body})),
  projectChecks: (projectId: string, signal?: AbortSignal) => call<ProjectChecks>(getProjectChecks({...generatedOptions(signal), path: {projectId}})),
  updateProjectChecks: (projectId: string, body: ProjectChecksUpdate) => call<ProjectChecks>(updateProjectChecks({...generatedOptions(), path: {projectId}, headers: idempotencyHeaders(), body})),
  suggestProjectChecks: (projectId: string, capsuleId?: string, signal?: AbortSignal) => call<CheckSuggestion>(suggestProjectChecks({...generatedOptions(signal), path: {projectId}, query: capsuleId ? {capsuleId} : {}})),
  checkRuns: (capsuleId: string, signal?: AbortSignal) => call<CheckRunPage>(listCapsuleCheckRuns({...generatedOptions(signal), path: {capsuleId}, query: {limit: 10}})),
  createCheckRun: (capsuleId: string) => call<CheckRun>(createCapsuleCheckRun({...generatedOptions(), path: {capsuleId}, headers: idempotencyHeaders(), body: {} as CheckRunRequest})),
  checkRun: (checkRunId: string, signal?: AbortSignal) => call<CheckRun>(getCheckRun({...generatedOptions(signal), path: {checkRunId}})),
  cancelCheckRun: (checkRunId: string, expectedResourceVersion: number) => call<CheckRun>(cancelCheckRun({...generatedOptions(), path: {checkRunId}, body: {expectedResourceVersion}})),
  setCheckAutoRework: (capsuleId: string, body: CheckAutoReworkRequest) => call<CheckAutoReworkRequest>(setCapsuleCheckAutoRework({...generatedOptions(), path: {capsuleId}, body})),
  remoteCI: (capsuleId: string, signal?: AbortSignal) => call<RemoteCi>(getCapsuleRemoteCi({...generatedOptions(signal), path: {capsuleId}})),
  allRoutines: (signal?: AbortSignal) => call<RoutineList>(listRoutines({...generatedOptions(signal)})),
  routines: (projectId: string, signal?: AbortSignal) => call<RoutineList>(listProjectRoutines({...generatedOptions(signal), path: {projectId}})),
  createRoutine: (projectId: string, body: CreateRoutineRequest) => call<Routine>(createProjectRoutine({...generatedOptions(), path: {projectId}, headers: idempotencyHeaders(), body})),
  routine: (routineId: string, signal?: AbortSignal) => call<Routine>(getRoutine({...generatedOptions(signal), path: {routineId}})),
  updateRoutine: (routineId: string, body: UpdateRoutineRequest) => call<Routine>(updateRoutine({...generatedOptions(), path: {routineId}, headers: idempotencyHeaders(), body})),
  deleteRoutine: (routineId: string, expectedResourceVersion: number) => call<unknown>(deleteRoutine({...generatedOptions(), path: {routineId}, headers: idempotencyHeaders(), body: {expectedResourceVersion}})),
  runRoutine: (routineId: string) => call<RoutineFire>(runRoutine({...generatedOptions(), path: {routineId}, headers: idempotencyHeaders()})),
  routineFires: (routineId: string, signal?: AbortSignal) => call<RoutineFirePage>(listRoutineFires({...generatedOptions(signal), path: {routineId}, query: {limit: 20}})),
  reportedModels: (projectId: string, harness: string, signal?: AbortSignal) => call<ReportedModels>(getReportedModels({...generatedOptions(signal), path: {projectId, harness}})),
  projectThreadIntent: (intentId: string, signal?: AbortSignal) => call<ProjectThreadIntent>(getProjectThreadIntent({...generatedOptions(signal), path: {intentId}})),
  capsule: (capsuleId: string, signal?: AbortSignal) =>
    call<Capsule>(
      getCapsule({ ...generatedOptions(signal), path: { capsuleId } }),
    ),
  runs: (capsuleId: string, signal?: AbortSignal) =>
    call<RunPage>(
      listRuns({
        ...generatedOptions(signal),
        path: { capsuleId },
        query: { limit: 100 },
      }),
    ),
  harnessProfiles: (capsuleId: string, signal?: AbortSignal) =>
    call<HarnessProfilePage>(
      listHarnessProfiles({
        ...generatedOptions(signal),
        path: { capsuleId },
      }),
    ),
  threads: (capsuleId: string, signal?: AbortSignal) =>
    call<ThreadPage>(
      listThreads({
        ...generatedOptions(signal),
        path: { capsuleId },
        query: { limit: 100 },
      }),
    ),
  thread: (threadId: string, signal?: AbortSignal) =>
    call<Thread>(
      getThread({ ...generatedOptions(signal), path: { threadId } }),
    ),
  threadBlocks: async (
    threadId: string,
    initialAfter = 0,
    signal?: AbortSignal,
  ): Promise<ThreadBlockPage> => {
    const maxBlocks = 400;
    if (initialAfter === 0) {
      // Single-RTT tail load: fetch the newest bounded window directly from the
      // server instead of walking forward from cursor 0 in 100-block pages.
      const page = await call<ThreadBlockPage>(
        listThreadBlocks({
          ...generatedOptions(signal),
          path: { threadId },
          query: { tail: true, limit: maxBlocks },
        }),
      );
      return {
        ...page,
        items: Array.isArray(page.items) ? page.items : [],
      };
    }
    const maxPages = 100;
    let after = initialAfter;
    let items: ThreadBlockPage["items"] = [];
    let gap: ThreadBlockPage["gap"];
    for (let pageNumber = 0; pageNumber < maxPages; pageNumber += 1) {
      const page = await call<ThreadBlockPage>(
        listThreadBlocks({
          ...generatedOptions(signal),
          path: { threadId },
          query: { after, limit: 100 },
        }),
      );
      const pageItems = Array.isArray(page.items) ? page.items : [];
      items = [...items, ...pageItems].slice(-maxBlocks);
      gap ??= page.gap;
      if (!page.more) {
        return { items, nextCursor: page.nextCursor, more: false, gap };
      }
      if (page.nextCursor <= after) {
        throw new MeridianAPIError(
          "Thread block cursor did not advance",
          "invalid_cursor",
        );
      }
      after = page.nextCursor;
    }
    return { items, nextCursor: after, more: true, gap };
  },
  createThread: (
    capsuleId: string,
    harness: string,
    firstMessage?: string,
    start = false,
    signal?: AbortSignal,
  ) =>
    call<ThreadMutationResult>(
      createThread({
        ...generatedOptions(signal),
        path: { capsuleId },
        headers: idempotencyHeaders(),
        body: {
          harness,
          ...(firstMessage === undefined ? {} : { firstMessage }),
          start,
        },
      }),
    ),
  threadSession: (
    action: "start" | "resume" | "cancel",
    threadId: string,
    expectedResourceVersion: number,
    signal?: AbortSignal,
  ) => {
    const options = {
      ...generatedOptions(signal),
      path: { threadId },
      headers: idempotencyHeaders(),
      body: { expectedResourceVersion },
    };
    const operation =
      action === "start"
        ? startThread(options)
        : action === "resume"
          ? resumeThread(options)
          : cancelThread(options);
    return call<ThreadMutationResult>(operation);
  },
  sendThreadMessage: (
    threadId: string,
    expectedResourceVersion: number,
    content: string,
    delivery?: "steer" | SendMessageOptions,
    signal?: AbortSignal,
  ) => {
    const options: SendMessageOptions =
      delivery !== undefined && typeof delivery === "object" ? delivery : { delivery, signal };
    const key = options.idempotencyKey ?? idempotencyKey();
    return call<ThreadMutationResult>(
      sendThreadMessage({
        ...generatedOptions(options.signal),
        path: { threadId },
        headers: { "Idempotency-Key": key },
        body: {
          expectedResourceVersion,
          content,
          ...(options.delivery === "steer" ? { delivery: "steer" as const } : {}),
          ...(options.attachments && options.attachments.length > 0
            ? { attachments: options.attachments }
            : {}),
        },
      }),
    ).catch((error) => {
      throw new ThreadMessageError(normalizeAPIError(error), key, expectedResourceVersion);
    });
  },
  respondThread: (
    threadId: string,
    body: ThreadResponseRequest,
    signal?: AbortSignal,
  ) =>
    call<ThreadMutationResult>(
      respondThread({
        ...generatedOptions(signal),
        path: { threadId },
        headers: idempotencyHeaders(),
        body,
      }),
    ),
  setThreadModel: (
    threadId: string,
    expectedResourceVersion: number,
    model: string,
    signal?: AbortSignal,
  ) =>
    call<ThreadMutationResult>(
      setThreadModel({
        ...generatedOptions(signal),
        path: { threadId },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion, model },
      }),
    ),
  setThreadEffort: (
    threadId: string,
    expectedResourceVersion: number,
    effort: string,
    signal?: AbortSignal,
  ) =>
    call<ThreadMutationResult>(
      setThreadEffort({
        ...generatedOptions(signal),
        path: { threadId },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion, effort },
      }),
    ),
  archiveThread: (
    threadId: string,
    expectedResourceVersion: number,
    signal?: AbortSignal,
  ) =>
    call<Thread>(
      archiveThread({
        ...generatedOptions(signal),
        path: { threadId },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion },
      }),
    ),
  pinThread: (
    threadId: string,
    expectedResourceVersion: number,
    signal?: AbortSignal,
  ) =>
    call<Thread>(
      pinThread({
        ...generatedOptions(signal),
        path: { threadId },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion },
      }),
    ),
  unpinThread: (
    threadId: string,
    expectedResourceVersion: number,
    signal?: AbortSignal,
  ) =>
    call<Thread>(
      unpinThread({
        ...generatedOptions(signal),
        path: { threadId },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion },
      }),
    ),
  // Makes an existing plain Thread a lead (ADR 0059). restarted says whether
  // the agent restarted its session now; otherwise it picks up the role
  // before the next message.
  makeThreadLead: (
    threadId: string,
    expectedResourceVersion: number,
    coordination: CoordinationPolicy,
    signal?: AbortSignal,
  ) =>
    call<MakeThreadLeadResponse>(
      makeThreadLead({
        ...generatedOptions(signal),
        path: { threadId },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion, coordination },
      }),
    ),
  deleteThread: (
    threadId: string,
    expectedResourceVersion: number,
    signal?: AbortSignal,
  ) =>
    call<Thread>(
      deleteThread({
        ...generatedOptions(signal),
        path: { threadId },
        headers: idempotencyHeaders(),
        body: {
          expectedResourceVersion,
          confirmation: "crypto-shred",
        },
      }),
    ),
  run: (runId: string, signal?: AbortSignal) =>
    call<Run>(getRun({ ...generatedOptions(signal), path: { runId } })),
  events: (runId: string, after = 0, signal?: AbortSignal, tail?: number) =>
    call<RunEventPage>(
      listRunEvents({
        ...generatedOptions(signal),
        path: { runId },
        query: tail === undefined ? { after, limit: 1000 } : { limit: tail, tail: true },
      }),
    ),
  gitStatus: (capsuleId: string, signal?: AbortSignal) =>
    call<GitResult>(
      getCapsuleGitStatus({
        ...generatedOptions(signal),
        path: { capsuleId },
      }),
    ),
  gitDiff: (capsuleId: string, signal?: AbortSignal) =>
    call<GitResult>(
      getCapsuleGitDiff({
        ...generatedOptions(signal),
        path: { capsuleId },
      }),
    ),
  workspaceFiles: (capsuleId: string, path = "", signal?: AbortSignal) =>
    call<WorkspaceFilePage>(
      listCapsuleFiles({
        ...generatedOptions(signal),
        path: { capsuleId },
        query: { path, limit: 256 },
      }),
    ),
  workspaceFile: (capsuleId: string, path: string, signal?: AbortSignal) =>
    call<WorkspaceFile>(
      readCapsuleFile({
        ...generatedOptions(signal),
        path: { capsuleId },
        query: { path },
      }),
    ),
  deliveryInspection: (capsuleId: string, signal?: AbortSignal) =>
    call<DeliveryInspection>(
      inspectCapsuleDelivery({
        ...generatedOptions(signal),
        path: { capsuleId },
      }),
    ),
  delivery: (deliveryId: string, signal?: AbortSignal) =>
    call<Delivery>(
      getDelivery({
        ...generatedOptions(signal),
        path: { deliveryId },
      }),
    ),
  deliveries: (capsuleId: string, signal?: AbortSignal) =>
    call<{ items: Delivery[] }>(
      listCapsuleDeliveries({
        ...generatedOptions(signal),
        path: { capsuleId },
        query: { limit: 20 },
      }),
    ),
  approveDelivery: (delivery: Delivery, body: ApproveDeliveryRequest, signal?: AbortSignal) =>
    call<Delivery>(
      postApproveDelivery({
        ...generatedOptions(signal),
        path: { deliveryId: delivery.id },
        headers: idempotencyHeaders(),
        body,
      }),
    ),
  rejectDelivery: (delivery: Delivery, signal?: AbortSignal) =>
    call<Delivery>(
      postRejectDelivery({
        ...generatedOptions(signal),
        path: { deliveryId: delivery.id },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion: delivery.resourceVersion },
      }),
    ),
  createDelivery: (
    capsuleId: string,
    body: CreateDeliveryRequest,
    signal?: AbortSignal,
  ) =>
    call<Delivery>(
      createCapsuleDelivery({
        ...generatedOptions(signal),
        path: { capsuleId },
        headers: idempotencyHeaders(),
        body,
      }),
    ),
  moments: (capsuleId: string, signal?: AbortSignal) =>
    call<MomentPage>(
      listMoments({
        ...generatedOptions(signal),
        path: { capsuleId },
        query: { limit: 100 },
      }),
    ),
  moment: (momentId: string, signal?: AbortSignal) =>
    call<Moment>(
      getMoment({ ...generatedOptions(signal), path: { momentId } }),
    ),
  timeline: (timelineId: string, signal?: AbortSignal) =>
    call<TimelineView>(
      getTimeline({ ...generatedOptions(signal), path: { timelineId } }),
    ),
  lifecycle: (
    action: "pause" | "resume" | "delete" | "retry",
    capsuleId: string,
    expectedResourceVersion: number,
    signal?: AbortSignal,
    force = false,
  ) => {
    const options = {
      ...generatedOptions(signal),
      path: { capsuleId },
      headers: idempotencyHeaders(),
      body: { expectedResourceVersion, ...(action === "delete" && force ? { force: true } : {}) },
    };
    const operation =
      action === "pause"
        ? pauseCapsule(options)
        : action === "resume"
          ? resumeCapsule(options)
          : action === "retry" ? retryCapsule(options) : deleteCapsule(options);
    return call<Capsule>(operation);
  },
  seal: (
    capsuleId: string,
    expectedResourceVersion: number,
    signal?: AbortSignal,
  ) =>
    call<SealResult>(
      sealCapsule({
        ...generatedOptions(signal),
        path: { capsuleId },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion },
      }),
    ),
  upgradeCapsule: (
    capsuleId: string,
    expectedResourceVersion: number,
    signal?: AbortSignal,
  ) =>
    call<Capsule>(
      upgradeCapsule({
        ...generatedOptions(signal),
        path: { capsuleId },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion },
      }),
    ),
  cancelRun: (
    runId: string,
    expectedResourceVersion: number,
    signal?: AbortSignal,
  ) =>
    call<Run>(
      cancelRun({
        ...generatedOptions(signal),
        path: { runId },
        headers: idempotencyHeaders(),
        body: { expectedResourceVersion },
      }),
    ),
  startRun: (
    capsuleId: string,
    harness: string,
    signal?: AbortSignal,
  ) =>
    call<Run>(
      startRun({
        ...generatedOptions(signal),
        path: { capsuleId },
        headers: idempotencyHeaders(),
        body: { harness, prompt: "" },
      }),
    ),
  attachTicket: (runId: string, after: number, signal?: AbortSignal) =>
    call<AttachTicket>(
      createRunAttachTicket({
        ...generatedOptions(signal),
        path: { runId },
        query: { after },
      }),
    ),
  listEndpointModels: (body: ListEndpointModelsRequestWritable) =>
    call<EndpointModelList>(listEndpointModels({ ...generatedOptions(), body })),
  shellTicket: (capsuleId: string, signal?: AbortSignal) =>
    call<AttachTicket>(
      createShellAttachTicket({
        ...generatedOptions(signal),
        path: { capsuleId },
      }),
    ),
  previewPorts: (capsuleId: string, signal?: AbortSignal) =>
    call<PreviewPortPage>(
      listCapsulePreviewPorts({
        ...generatedOptions(signal),
        path: { capsuleId },
      }),
    ),
  // Notes (ADR 0060). Project notes belong to the Project and only the
  // operator writes them; working notes belong to one lead tree. Every
  // mutation carries the revision the editor opened and an Idempotency-Key.
  projectNotes: (projectId: string, signal?: AbortSignal) =>
    call<NoteList>(listProjectNotes({ ...generatedOptions(signal), path: { projectId } })),
  projectNote: (projectId: string, noteName: string, revision?: number, signal?: AbortSignal) =>
    call<NoteContent>(getProjectNote({
      ...generatedOptions(signal),
      path: { projectId, noteName },
      ...(revision === undefined ? {} : { query: { revision } }),
    })),
  putProjectNote: (projectId: string, noteName: string, body: WriteNoteRequest) =>
    call<NoteSummary>(putProjectNote({ ...generatedOptions(), path: { projectId, noteName }, headers: idempotencyHeaders(), body })),
  deleteProjectNote: (projectId: string, noteName: string, body: DeleteNoteRequest) =>
    call<NoteSummary>(deleteProjectNote({ ...generatedOptions(), path: { projectId, noteName }, headers: idempotencyHeaders(), body })),
  restoreProjectNote: (projectId: string, noteName: string, body: RestoreNoteRequest) =>
    call<NoteSummary>(restoreProjectNote({ ...generatedOptions(), path: { projectId, noteName }, headers: idempotencyHeaders(), body })),
  projectNoteRevisions: (projectId: string, noteName: string, signal?: AbortSignal) =>
    call<NoteHistory>(listProjectNoteRevisions({ ...generatedOptions(signal), path: { projectId, noteName } })),
  shredProjectNotes: (projectId: string) =>
    call<void>(shredProjectNotes({ ...generatedOptions(), path: { projectId }, headers: idempotencyHeaders() })),
  workingNotes: (grantId: string, signal?: AbortSignal) =>
    call<NoteList>(listWorkingNotes({ ...generatedOptions(signal), path: { grantId } })),
  workingNote: (grantId: string, noteName: string, revision?: number, signal?: AbortSignal) =>
    call<NoteContent>(getWorkingNote({
      ...generatedOptions(signal),
      path: { grantId, noteName },
      ...(revision === undefined ? {} : { query: { revision } }),
    })),
  putWorkingNote: (grantId: string, noteName: string, body: WriteNoteRequest) =>
    call<NoteSummary>(putWorkingNote({ ...generatedOptions(), path: { grantId, noteName }, headers: idempotencyHeaders(), body })),
  deleteWorkingNote: (grantId: string, noteName: string, body: DeleteNoteRequest) =>
    call<NoteSummary>(deleteWorkingNote({ ...generatedOptions(), path: { grantId, noteName }, headers: idempotencyHeaders(), body })),
  restoreWorkingNote: (grantId: string, noteName: string, body: RestoreNoteRequest) =>
    call<NoteSummary>(restoreWorkingNote({ ...generatedOptions(), path: { grantId, noteName }, headers: idempotencyHeaders(), body })),
  workingNoteRevisions: (grantId: string, noteName: string, signal?: AbortSignal) =>
    call<NoteHistory>(listWorkingNoteRevisions({ ...generatedOptions(signal), path: { grantId, noteName } })),
  shredWorkingNotes: (grantId: string) =>
    call<void>(shredWorkingNotes({ ...generatedOptions(), path: { grantId }, headers: idempotencyHeaders() })),
  promoteWorkingNote: (grantId: string, noteName: string) =>
    call<NoteProposalSummary>(promoteWorkingNote({ ...generatedOptions(), path: { grantId, noteName }, headers: idempotencyHeaders() })),
  setProjectNotesDelivery: (projectId: string, notesDelivery: NotesDelivery, expectedVersion: number) =>
    call<NotesDeliverySetting>(setProjectNotesDelivery({
      ...generatedOptions(),
      path: { projectId },
      headers: idempotencyHeaders(),
      body: { notesDelivery, expectedVersion },
    })),
  projectNoteProposals: (projectId: string, pending = true, signal?: AbortSignal) =>
    call<NoteProposalList>(listProjectNoteProposals({ ...generatedOptions(signal), path: { projectId }, query: { pending } })),
  pendingNoteProposals: (signal?: AbortSignal) =>
    call<NoteProposalList>(listPendingNoteProposals(generatedOptions(signal))),
  noteProposal: (proposalId: string, signal?: AbortSignal) =>
    call<NoteProposalReview>(getNoteProposal({ ...generatedOptions(signal), path: { proposalId } })),
  approveNoteProposal: (proposalId: string, body: ApproveNoteProposalRequest) =>
    call<NoteProposalSummary>(approveNoteProposal({ ...generatedOptions(), path: { proposalId }, headers: idempotencyHeaders(), body })),
  rejectNoteProposal: (proposalId: string) =>
    call<NoteProposalSummary>(rejectNoteProposal({ ...generatedOptions(), path: { proposalId }, headers: idempotencyHeaders() })),
  threadNotes: (threadId: string, signal?: AbortSignal) =>
    call<ThreadNotes>(getThreadNotes({ ...generatedOptions(signal), path: { threadId } })),
  workQueue: (threadId: string, signal?: AbortSignal) =>
    call<WorkQueue>(getThreadWorkQueue({ ...generatedOptions(signal), path: { threadId } })),
  updateWorkQueue: (threadId: string, body: UpdateWorkQueueRequest) =>
    call<WorkQueue>(updateThreadWorkQueue({ ...generatedOptions(), path: { threadId }, headers: idempotencyHeaders(), body })),
  addWorkQueueItem: (threadId: string, body: AddWorkQueueItemRequest) =>
    call<WorkQueueItem>(addWorkQueueItem({ ...generatedOptions(), path: { threadId }, headers: idempotencyHeaders(), body })),
  updateWorkQueueItem: (threadId: string, itemId: string, body: UpdateWorkQueueItemRequest) =>
    call<WorkQueueItem>(updateWorkQueueItem({ ...generatedOptions(), path: { threadId, itemId }, headers: idempotencyHeaders(), body })),
  reorderWorkQueue: (threadId: string, body: ReorderWorkQueueRequest) =>
    call<WorkQueue>(reorderWorkQueue({ ...generatedOptions(), path: { threadId }, headers: idempotencyHeaders(), body })),
  previewTicket: (
    capsuleId: string,
    port: number,
    signal?: AbortSignal,
  ) =>
    call<PreviewTicket>(
      createCapsulePreviewTicket({
        ...generatedOptions(signal),
        path: { capsuleId, port },
      }),
    ),
  projectScreen: (projectId: string, signal?: AbortSignal) =>
    call<ProjectScreenSettings>(
      getProjectScreen({ ...generatedOptions(signal), path: { projectId } }),
    ),
  updateProjectScreen: (projectId: string, body: PutProjectScreenRequest) =>
    call<ProjectScreenSettings>(
      putProjectScreen({ ...generatedOptions(), path: { projectId }, body }),
    ),
  capsuleScreen: (capsuleId: string, signal?: AbortSignal) =>
    call<ScreenStatus>(
      getCapsuleScreen({ ...generatedOptions(signal), path: { capsuleId } }),
    ),
  startCapsuleScreen: (capsuleId: string, initialUrl?: string) =>
    call<ScreenStatus>(
      startCapsuleScreen({
        ...generatedOptions(),
        path: { capsuleId },
        ...(initialUrl ? { body: { initialUrl } } : {}),
      }),
    ),
  stopCapsuleScreen: (capsuleId: string) =>
    call<ScreenStatus>(
      stopCapsuleScreen({ ...generatedOptions(), path: { capsuleId } }),
    ),
  screenTicket: (
    capsuleId: string,
    mode: "view" | "control" = "view",
    takeover = false,
    signal?: AbortSignal,
  ) =>
    call<AttachTicket>(
      createScreenTicket({
        ...generatedOptions(signal),
        path: { capsuleId },
        body: { mode, takeover },
      }),
    ),
  captureCapsuleScreenshot: (capsuleId: string, caption?: string, fullPage = false) =>
    call<CapsuleMediaArtifact>(
      captureCapsuleScreenshot({
        ...generatedOptions(),
        path: { capsuleId },
        body: { ...(caption ? { caption } : {}), ...(fullPage ? { fullPage } : {}) },
      }),
    ),
  startCapsuleRecording: (capsuleId: string) =>
    call<ScreenStatus>(
      startCapsuleRecording({ ...generatedOptions(), path: { capsuleId } }),
    ),
  stopCapsuleRecording: (capsuleId: string, caption?: string) =>
    call<CapsuleMediaArtifact>(
      stopCapsuleRecording({
        ...generatedOptions(),
        path: { capsuleId },
        ...(caption ? { body: { caption } } : {}),
      }),
    ),
  capsuleMedia: (capsuleId: string, signal?: AbortSignal) =>
    call<CapsuleMediaList>(
      listCapsuleMedia({ ...generatedOptions(signal), path: { capsuleId } }),
    ),
  deleteCapsuleMedia: (capsuleId: string, mediaId: string) =>
    call<void>(
      deleteCapsuleMedia({ ...generatedOptions(), path: { capsuleId, mediaId } }),
    ),
};
