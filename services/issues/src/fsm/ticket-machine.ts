import type { PrismaClient } from "@prisma/client";
import { ALLOWED_TRANSITIONS } from "./transitions.js";
import { formatUtc } from "../time/parseBlockedUntil.js";

export function validateTransition(
  from: string,
  to: string,
): { valid: boolean; error?: string } {
  if (from === to) {
    return { valid: false, error: `Already in state ${from}` };
  }

  const allowed = ALLOWED_TRANSITIONS[from];
  if (!allowed) {
    return { valid: false, error: `Unknown state: ${from}` };
  }

  if (!allowed.includes(to)) {
    return {
      valid: false,
      error: `Cannot transition from ${from} to ${to}. Allowed transitions: ${allowed.join(", ")}`,
    };
  }

  return { valid: true };
}

/** True while a time block is in force: blockedUntil is set and now < blockedUntil. */
export function isTimeBlocked(
  blockedUntil: Date | null | undefined,
  now: Date = new Date(),
): boolean {
  return blockedUntil != null && now.getTime() < blockedUntil.getTime();
}

export async function checkBlockerGuard(
  ticketId: string,
  prisma: PrismaClient,
  ticket?: { blockedUntil?: Date | null },
  now: Date = new Date(),
): Promise<{ allowed: boolean; error?: string }> {
  if (ticket && isTimeBlocked(ticket.blockedUntil, now)) {
    return {
      allowed: false,
      error: `Ticket is blocked until ${formatUtc(ticket.blockedUntil!)}`,
    };
  }

  const unresolvedCount = await prisma.blockRelation.count({
    where: {
      blockedId: ticketId,
      blocker: { state: { not: "CLOSED" } },
    },
  });

  if (unresolvedCount > 0) {
    return {
      allowed: false,
      error: `Ticket has ${unresolvedCount} unresolved blocker(s)`,
    };
  }

  return { allowed: true };
}
