import type { Agent as AgentBase } from "./gen/hub/v1/hub_pb";

export interface User {
  id: string;
  login: string;
  displayName: string;
  avatarUrl?: string;
}

export interface AuthPayload {
  token: string;
  refreshToken: string;
  user: User;
}

export type TicketState = "BACKLOG" | "REFINED" | "IN_PROGRESS" | "CLOSED";
export type Priority = "HIGHEST" | "HIGH" | "MEDIUM" | "LOW" | "LOWEST";

export interface Label {
  id: string;
  name: string;
  color: string;
}

export interface Ticket {
  id: string;
  number: number;
  title: string;
  description?: string;
  acceptanceCriteria?: string;
  state: TicketState;
  storyPoints?: number;
  priority: Priority;
  assignee?: User;
  labels: Label[];
  blockedBy: { id: string; state: TicketState }[];
  /** UTC instant (ISO 8601) the ticket is time-blocked until; stays set after it passes until cleared. */
  blockedUntil?: string | null;
  /** Zone the block was written in (IANA name, "UTC" or an offset like "+02:00"). */
  blockedUntilZone?: string | null;
  blockedUntilReason?: string | null;
  /** Server-computed at read time; the UI re-computes from blockedUntil so badges drop without a refetch. */
  isTimeBlocked?: boolean;
  isBlocked?: boolean;
}

export interface Comment {
  id: string;
  body: string;
  author: User;
  createdAt: string;
}

export interface RelatedTicket {
  id: string;
  number: number;
  title: string;
  state: TicketState;
}

export interface TicketDetail extends Ticket {
  project: Project;
  comments: Comment[];
  blocks: RelatedTicket[];
  blockedBy: RelatedTicket[];
  createdAt: string;
  updatedAt: string;
}

export interface Project {
  id: string;
  name: string;
  repository?: string;
}

// Agent Hub types — generated from services/agent-hub/proto/hub/v1/hub.proto
export type { AgentProfile, Session, CreateSessionRequest } from "./gen/hub/v1/hub_pb";
export type AgentStatus = "online" | "offline";
// Narrow the proto-generated status field from `string` to the known union type.
// The generated code uses `string` because proto3 has no TypeScript enum support;
// this wrapper restores compile-time exhaustiveness checking for all consumers.
export type Agent = Omit<AgentBase, "status"> & { status: AgentStatus };
export type SessionState = "creating" | "running" | "stopped" | "error" | "destroying";

export interface ActiveSessionInfo {
  name: string;
  state: SessionState;
  sessionId?: string;   // the session UUID, for fetching output
  agentName?: string;   // the agentd instance name, for fetching output
  repoUrl?: string;     // repo the session was launched against, for unprefixed-name matching
}
