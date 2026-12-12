import type { PrismaClient } from "@prisma/client";

export const CLEANUP_INTERVAL_MS = 60 * 60 * 1000; // 1 hour

export async function cleanupExpiredTokens(prisma: PrismaClient) {
  const now = new Date();

  const [refreshResult, revokedResult] = await Promise.all([
    prisma.refreshToken.deleteMany({
      where: { expiresAt: { lt: now } },
    }),
    prisma.revokedToken.deleteMany({
      where: { expiresAt: { lt: now } },
    }),
  ]);

  const total = refreshResult.count + revokedResult.count;
  if (total > 0) {
    console.log(
      `Token cleanup: deleted ${refreshResult.count} expired refresh tokens, ${revokedResult.count} expired revoked tokens`
    );
  }
}

export interface CleanupSchedule {
  /** Cancel the pending run and stop rescheduling. A run already in progress finishes. */
  stop(): void;
}

export function startCleanupSchedule(prisma: PrismaClient): CleanupSchedule {
  let stopped = false;
  let timer: NodeJS.Timeout | undefined;

  function scheduleNext(): void {
    if (stopped) return;
    timer = setTimeout(async () => {
      try {
        await cleanupExpiredTokens(prisma);
      } catch (err) {
        console.error("Token cleanup failed:", err);
      }
      scheduleNext();
    }, CLEANUP_INTERVAL_MS);
  }

  cleanupExpiredTokens(prisma).catch((err) => {
    console.error("Token cleanup failed:", err);
  });

  scheduleNext();

  return {
    stop() {
      stopped = true;
      clearTimeout(timer);
    },
  };
}
