import { gql } from "graphql-request";
import { getClient } from "./client.js";

export interface MeUser {
  id: string;
  login: string;
}

const ME_ID = gql`
  query MeId {
    me {
      id
      login
    }
  }
`;

// CUIDs are 25 lowercase alphanumerics starting with "c" (e.g. "cmmrvxhuh0000qy01brfrcipg").
const CUID_RE = /^c[a-z0-9]{24}$/;

export function isCuid(value: string): boolean {
  return CUID_RE.test(value);
}

async function fetchMe(): Promise<MeUser | null> {
  const data = await getClient().request<{ me: MeUser | null }>(ME_ID);
  return data.me;
}

/**
 * Resolve a `--user` value to a user CUID.
 *
 * Accepts a CUID (returned as-is), `me`, or the caller's own login (with or
 * without a leading `@`). The API has no lookup by login, so another user's
 * login can't be resolved; that case throws an error saying to pass a CUID.
 */
export async function resolveUserId(
  user: string,
  getMe: () => Promise<MeUser | null> = fetchMe,
): Promise<string> {
  const value = user.trim();
  if (isCuid(value)) return value;

  const me = await getMe();
  if (!me) {
    throw new Error("Not authenticated. Run `issues auth login` first.");
  }

  const login = value.replace(/^@/, "");
  if (login.toLowerCase() === "me" || login.toLowerCase() === me.login.toLowerCase()) {
    return me.id;
  }

  throw new Error(
    `Cannot resolve user "${value}": only "me", your own login ("${me.login}"), or a user CUID is accepted.`,
  );
}
