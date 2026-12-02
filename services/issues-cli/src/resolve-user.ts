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
 * `me` or the caller's own login (with or without a leading `@`) resolves to
 * the caller's id. Anything else is returned unchanged and treated as a user
 * id by the server. The API has no lookup by login, so another user's login
 * fails server-side with "User not found".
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

  // Anything else is passed through as a user ID: IDs aren't guaranteed to be
  // cuid-shaped (e.g. seeded test users), so let the server decide.
  return value;
}
