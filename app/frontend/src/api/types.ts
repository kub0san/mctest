// Wire types mirror the daemon's Go structs (internal/daemon/api, ws and
// instance). Fields that have no Go `json` tag keep their Go names: that is
// what encoding/json puts on the wire, so PascalCase here is deliberate.

/** JsonObject is a payload whose Go owner has not defined a shape yet. */
export type JsonObject = Record<string, unknown>;

/** Health is GET /health's body (api/server.go). */
export interface Health {
  status: string;
  version: string;
  commit: string;
  uptime_seconds: number;
  time: string;
}

/** SystemInfo is GET /system/info's body (api/system.go). */
export interface SystemInfo {
  version: string;
  commit: string;
  go_version: string;
  platform: string;
  uptime_seconds: number;
  started_at: string;
  daemon_port: number;
}

/** WsTicket is POST /ws-ticket's body (ws/ticket.go). */
export interface WsTicket {
  ticket: string;
  scope: string;
  expires_at: string;
}

/** Event is one activity/event row (ws/events.go). */
export interface Event {
  seq: number;
  time?: string;
  type: string;
  instance_id?: string;
  owner?: string;
  session_id?: string;
  action?: string;
  result?: string;
  detail?: string;
}

/** Operation states (instance/state.go); `succeeded` and `failed` are terminal. */
export type OperationState = "queued" | "running" | "succeeded" | "failed";

/** OpError is an operation's persisted error report (instance/state.go). */
export interface OpError {
  Code: string;
  Message: string;
  Retryable: boolean;
  Diagnostics: string;
}

/** Operation is one persisted mutating operation (instance/state.go). */
export interface Operation {
  ID: string;
  Kind: string;
  InstanceID: string;
  State: OperationState | string;
  Progress: number;
  Error: OpError | null;
  TerminalIntent: string;
}

/** Slot is an instance's reserved port block (instance/ports.go). */
export interface Slot {
  Index: number;
  InstanceID: string;
  Game: number;
  DevMCP: number;
  PaperWS: number;
}

/** Instance is one managed server (instance/state.go). */
export interface Instance {
  ID: string;
  State: string;
  Category: string;
  Owner: string;
  CleanupPolicy: string;
  TTLHours: number;
  ExpiresAt: string;
  LastActivity: string;
  Dir: string;
  HeapMB: number;
  Slot: Slot;
  CredentialID: string;
  SessionID: string;
  TerminalIntent: string;
  ProtectedPersistent: boolean;
}

/** WorldSource names where an instance's world comes from (empty = fresh). */
export interface WorldSource {
  Kind: string;
  Path: string;
}

/** CreateRequest is POST /instances' body (instance/state.go). */
export interface CreateRequest {
  Software?: string;
  Version?: string;
  Build?: string;
  Channel?: string;
  HeapMB?: number;
  Autostart?: boolean;
  Category?: string;
  CleanupPolicy?: string;
  TTLHours?: number;
  PluginSets?: string[];
  ExplicitPlugins?: string[];
  ExcludePlugins?: string[];
  WorldSource?: WorldSource;
  CustomJarPath?: string;
}

/** LogChunk is GET /instances/{id}/logs' body (api/logs.go). */
export interface LogChunk {
  lines: string[];
  cursor: number;
}

/** FileEntry is one row of a file listing (api/files.go). */
export interface FileEntry {
  name: string;
  dir: boolean;
  size: number;
  mod_time: string;
}

/** FileList is GET /instances/{id}/files' body (api/files.go). */
export interface FileList {
  path: string;
  entries: FileEntry[];
}

/** FileContent is GET /instances/{id}/files/content's body (api/files.go). */
export interface FileContent {
  path: string;
  size: number;
  content: string;
}

/** ActivityPage is GET /activity's body (api/activity.go). */
export interface ActivityPage {
  items: Event[];
  next_cursor: number;
}

/** Credential is an authenticated client identity (auth/auth.go). */
export interface Credential {
  ID: string;
  /** "admin" or "agent" */
  Class: string;
  Name: string;
  AllowBuild: boolean;
  ExpiresAt: string | null;
}

/** CredentialsPage is GET /auth/credentials' body (api/auth.go). */
export interface CredentialsPage {
  credentials: Credential[];
}

/** AgentRequest is POST /auth/agents' body (api/auth.go). */
export interface AgentRequest {
  name: string;
  allow_build: boolean;
}

/** CredentialMinted is the one-time token reply of mint/rotate (api/auth.go). */
export interface CredentialMinted {
  ID?: string;
  Token: string;
}

/** Session is one agent session row (sessions/sessions.go). */
export interface Session {
  ID: string;
  CredentialID: string;
  ExternalID: string;
  Owner: string;
  LeaseExpiresAt: string;
  ClosedAt: string | null;
}

/** SessionRequest is POST /sessions' body (api/sessions.go). */
export interface SessionRequest {
  external_id?: string;
}

/** WaitRequest is POST /operations/{id}/wait's body (api/operations.go). */
export interface WaitRequest {
  timeout_ms?: number;
}

/** Player is one online player (instance/create.go). */
export interface Player {
  name: string;
}

/** PluginStatus is one plugin inventory row (instance/create.go). */
export interface PluginStatus {
  name: string;
  configured: boolean;
  enabled: boolean;
  category?: string;
  detail?: string;
}

/** Build is one server build (provision/channel.go). */
export interface Build {
  id: number;
  channel: string;
  Name: string;
  URL: string;
  SHA256: string;
  Size: number;
}

/** JavaRuntime is one registered JDK (provision/java.go). */
export interface JavaRuntime {
  Major: number;
  Version: string;
  Implementor: string;
  Path: string;
  Managed: boolean;
}

/** JavaList is GET /java's body (api/java.go). */
export interface JavaList {
  runtimes: JavaRuntime[];
}

/** EulaAcceptance is a recorded acceptance (eula/eula.go). */
export interface EulaAcceptance {
  accepted_at: string;
  accepted_by: string;
  eula_text_sha256: string;
}

/** EulaStatus is GET /eula's body (eula/eula.go). */
export interface EulaStatus {
  Accepted: boolean;
  Reason: string;
  Acceptance: EulaAcceptance | null;
}

/** PortConflict is one port clash found by recovery (daemon/recovery.go). */
export interface PortConflict {
  instance_id: string;
  port: number;
  role: string;
}

/** RecoveryReport is GET /recovery's body (daemon/recovery.go). */
export interface RecoveryReport {
  mode: string;
  report_path?: string;
  restored_from?: string;
  confirmed: boolean;
  conflicts: PortConflict[] | null;
  blocked_instances: string[] | null;
  salvaged_instances: string[] | null;
  missing_instance_dirs: string[] | null;
}

/** Settings is the config.toml document (api/settings.go). */
export type Settings = JsonObject;

/** SettingsPatch is a partial Settings keyed by the same field names. */
export type SettingsPatch = JsonObject;

/** Provider/Version rows are owned by their publishing tasks (P2.5, P5.x)
 * and have no Go shape yet. */
export type Provider = JsonObject;
export type Version = JsonObject;

/** Project is one registered buildable repository (project/registry.go). */
export interface Project {
  dir: string;
  task: string;
  jar_glob: string;
  timeout_ns: number;
}

/** ProjectsPage is GET /projects' body (api/projects.go). */
export interface ProjectsPage {
  projects: Project[];
}

/** BuildArtifact is POST /projects/{id}/build's body (project/artifact.go). */
export interface BuildArtifact {
  id: string;
  project_id: string;
  sha256: string;
  path: string;
  size: number;
  log?: string;
  created_at: string;
}

/** BaselineManifest is a baseline's stored manifest (baseline/manifest.go).
 * Only the fields the UI reads are typed; unknown ones are ignored. */
export interface BaselineManifest {
  id?: string;
  kind?: string;
  created_at?: string;
  owner?: string;
  instance_id?: string;
  files?: unknown[];
  jars?: unknown[];
  world_dirs?: string[];
  plugin_data_dirs?: string[];
  sanitized?: boolean;
  partially_sanitized?: boolean;
  allowed_identities?: { name: string; uuid?: string }[];
  sanitized_categories?: string[];
  unsanitized_categories?: string[];
}

/** Baseline is one captured baseline (baseline/manifest.go). */
export interface Baseline {
  id: string;
  kind: string;
  state: string;
  instance_id?: string;
  owner: string;
  dir: string;
  manifest: BaselineManifest;
  created_at: string;
}

/** RestoreReply is POST /baselines/{id}/restore's body (api/baselines.go). */
export interface RestoreReply {
  ok: boolean;
}

/** HubStatus is GET /hub and POST /hub/ensure's body (api/hub.go). */
export interface HubStatus {
  port: number;
  endpoint: string;
  listening: boolean;
  healthy: boolean;
  compatible: boolean;
  owned: boolean;
  spawned: boolean;
  version: string;
  instances: number;
  detail: string;
}

/** SnapshotRequest is POST /instances/{id}/snapshot's body. */
export interface SnapshotRequest {
  kind: string;
}

/** ResetRequest is POST /instances/{id}/reset's body. */
export interface ResetRequest {
  mode: string;
  clear_plugin_data?: boolean;
  confirm_paths?: string[];
}

/** ResetSummary is POST /instances/{id}/reset's body (api/instances.go). */
export interface ResetSummary {
  instance_id: string;
  mode: string;
  cleared_plugin_data: boolean;
  confirmed_paths: string[] | null;
}

/** BaselineRequest is POST /baselines' body. */
export interface BaselineRequest {
  instance_id: string;
  kind: string;
}

/** RestoreRequest is POST /baselines/{id}/restore's body. */
export interface RestoreRequest {
  instance_id: string;
}

/** ConsoleReply is POST /instances/{id}/console's body. */
export interface ConsoleReply {
  output: string;
}

/** ApiErrorPayload is the daemon's error envelope (plan §6.2). */
export interface ApiErrorPayload {
  code: string;
  message: string;
  retryable: boolean;
  diagnostics?: string;
}
