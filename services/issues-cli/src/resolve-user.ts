import { gql } from "graphql-request";
import { getClient } from "./client.js";
import { isCuid } from "./cuid.js";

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

/** The keyword that `--user` accepts to mean the authenticated caller. */
export const ME_KEYWORD = "me";

async function fetchMe(): Promise<MeUser | null> {
  const data = await getClient().request<{ me: MeUser | null }>(ME_ID);
  return data.me;
}

/**
 * Resolve a `--user` value to a user id.
 *
 * - A CUID is returned unchanged without contacting the server.
 * - The bare keyword `me` (case-insensitive) resolves to the caller's id and
 *   fails if the caller isn't authenticated. `@me` is not the keyword: it is
 *   treated as a login, so a real user named `me` isn't shadowed.
 * - The caller's own login (with or without a leading `@`, case-insensitive)
 *   resolves to the caller's id.
 * - Anything else is returned unchanged and treated as a user id by the
 *   server. IDs aren't always cuid-shaped (e.g. seeded test users), and the
 *   API has no lookup by login, so another user's login fails server-side
 *   with "User not found".
 *
 * Because ids and logins can't always be told apart, a failing or null `me`
 * lookup never blocks a value that isn't the `me` keyword: it is passed
 * through for the server to decide.
 */
export async function resolveUserId(
  user: string,
  getMe: () => Promise<MeUser | null> = fetchMe,
): Promise<string> {
  const value = user.trim();
  if (isCuid(value)) return value;

  if (value.toLowerCase() === ME_KEYWORD) {
    const me = await getMe();
    if (!me) {
      throw new Error("Not authenticated. Run `issues auth login` first.");
    }
    return me.id;
  }

  let me: MeUser | null = null;
  try {
    me = await getMe();
  } catch {
    // The value may be an explicit id: pass it through unchanged. If the
    // lookup failed for a real reason (e.g. not authenticated), the server
    // surfaces that error on the actual request.
  }

  const login = value.replace(/^@/, "");
  if (me && login.toLowerCase() === me.login.toLowerCase()) {
    return me.id;
  }
  return value;
}
