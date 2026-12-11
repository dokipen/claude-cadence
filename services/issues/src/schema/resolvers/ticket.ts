import type { PrismaClient, Ticket, Comment, User } from "@prisma/client";
import { Prisma } from "@prisma/client";
import type { Loaders } from "../../loaders.js";
import { validateTransition, checkBlockerGuard, isTimeBlocked } from "../../fsm/ticket-machine.js";
import { parseBlockedUntil, formatUtc, formatInZone } from "../../time/parseBlockedUntil.js";
import { GraphQLError } from "graphql";
import { requireAuth } from "./auth.js";

export interface Context {
  prisma: PrismaClient;
  loaders: Loaders;
  currentUser: User | null;
}

const VALID_STATES = new Set(["BACKLOG", "REFINED", "IN_PROGRESS", "CLOSED"]);
const VALID_PRIORITIES = new Set(["HIGHEST", "HIGH", "MEDIUM", "LOW", "LOWEST"]);
const MAX_PAGE_SIZE = 100;
const MAX_LABEL_NAMES = 20;
const MAX_LABEL_LENGTH = 100;
const MAX_BLOCK_REASON_LENGTH = 500;

// Invisible format characters: bidi marks, embeddings, overrides and isolates,
// zero-width space/non-joiner/joiner, word joiner, BOM, and the tag block.
// Keep in sync with INVISIBLE_RE in services/issues-cli/src/sanitize.ts.
// Written as escapes: the characters themselves would be a Trojan Source hazard.
const INVISIBLE_RE = /[\u{61c}\u{200b}-\u{200f}\u{202a}-\u{202e}\u{2060}\u{2066}-\u{2069}\u{feff}\u{e0000}-\u{e007f}]/gu;

/**
 * Sanitize a time-block reason: invisible format characters (bidi controls,
 * zero-width characters, tags) are removed, every whitespace run (CR, LF, TAB,
 * U+2028, U+2029, NEL, ...) becomes one space, remaining C0/DEL/C1 control
 * characters are removed, and the result is trimmed. Returns null when nothing
 * is left.
 */
export function sanitizeBlockReason(reason: string | null | undefined): string | null {
  if (reason == null) return null;
  const cleaned = reason
    .replace(INVISIBLE_RE, "")
    .replace(/[\s\u0085\u2028\u2029]+/g, " ")
    .replace(/[\u0000-\u001F\u007F-\u009F]/g, "")
    .replace(/ {2,}/g, " ")
    .trim();
  return cleaned ? cleaned : null;
}

/**
 * Render text as a CommonMark inline code span, so it reads as literal user
 * text and cannot inject links, images or other markdown. The fence is one
 * backtick longer than the longest backtick run in the text, and the text is
 * padded with a space when it starts or ends with a backtick.
 */
export function markdownCodeSpan(text: string): string {
  const longestRun = Math.max(0, ...(text.match(/`+/g) ?? []).map((run) => run.length));
  const fence = "`".repeat(longestRun + 1);
  const padded = text.startsWith("`") || text.endsWith("`") ? ` ${text} ` : text;
  return `${fence}${padded}${fence}`;
}

export const ticketResolvers = {
  Query: {
    ticket: async (_: unknown, { id }: { id: string }, { prisma }: Context) => {
      try {
        return await prisma.ticket.findUnique({ where: { id } });
      } catch (error) {
        console.error("ticket query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to fetch ticket", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    ticketByNumber: async (
      _: unknown,
      { projectId, number }: { projectId: string; number: number },
      { prisma }: Context
    ) => {
      try {
        return await prisma.ticket.findUnique({
          where: { projectId_number: { projectId, number } },
        });
      } catch (error) {
        console.error("ticketByNumber query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to fetch ticket by number", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    tickets: async (
      _: unknown,
      args: {
        state?: string;
        labelName?: string;
        labelNames?: string[];
        assigneeLogin?: string;
        isBlocked?: boolean;
        priority?: string;
        excludeLabelName?: string;
        excludePriority?: string;
        projectId?: string;
        first?: number;
        after?: string;
      },
      { prisma }: Context
    ) => {
      const { state, labelName, labelNames, assigneeLogin, isBlocked, priority, excludeLabelName, excludePriority, projectId, after } = args;
      const rawFirst = args.first ?? MAX_PAGE_SIZE;
      const first = Number.isFinite(rawFirst) ? Math.min(Math.max(1, rawFirst), MAX_PAGE_SIZE) : MAX_PAGE_SIZE;

      const where: Prisma.TicketWhereInput = {};

      if (state && !VALID_STATES.has(state)) {
        throw new GraphQLError(`Invalid state: ${state}. Must be one of: ${[...VALID_STATES].join(", ")}`, {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }

      if (state) {
        where.state = state;
      }

      if (priority && !VALID_PRIORITIES.has(priority)) {
        throw new GraphQLError(`Invalid priority: ${priority}. Must be one of: ${[...VALID_PRIORITIES].join(", ")}`, {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }
      if (excludePriority && !VALID_PRIORITIES.has(excludePriority)) {
        throw new GraphQLError(`Invalid excludePriority: ${excludePriority}. Must be one of: ${[...VALID_PRIORITIES].join(", ")}`, {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }
      if (priority && excludePriority && priority === excludePriority) {
        throw new GraphQLError(`priority and excludePriority cannot be the same value: ${priority}`, {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }

      if (priority && excludePriority) {
        where.priority = { equals: priority, not: excludePriority };
      } else if (priority) {
        where.priority = priority;
      } else if (excludePriority) {
        where.priority = { not: excludePriority };
      }

      if (labelNames && labelNames.length > 0) {
        if (labelNames.length > MAX_LABEL_NAMES) {
          throw new GraphQLError(`labelNames exceeds maximum of ${MAX_LABEL_NAMES} entries`, { extensions: { code: "BAD_USER_INPUT" } });
        }
        const filtered = labelNames.map(n => n.trim()).filter(n => n.length > 0);
        for (const n of filtered) {
          if (n.length > MAX_LABEL_LENGTH) {
            throw new GraphQLError(`Label name exceeds maximum length of ${MAX_LABEL_LENGTH}`, { extensions: { code: "BAD_USER_INPUT" } });
          }
        }
        if (filtered.length > 0) {
          where.labels = {
            some: {
              label: { name: { in: filtered } },
            },
          };
        }
      } else if (labelName) {
        const trimmedLabelName = labelName.trim();
        if (trimmedLabelName.length > 0) {
          if (trimmedLabelName.length > MAX_LABEL_LENGTH) {
            throw new GraphQLError(`labelName exceeds maximum length of ${MAX_LABEL_LENGTH}`, { extensions: { code: "BAD_USER_INPUT" } });
          }
          where.labels = {
            some: {
              label: { name: trimmedLabelName },
            },
          };
        }
      }

      if (excludeLabelName) {
        const trimmedExclude = excludeLabelName.trim();
        if (trimmedExclude.length > MAX_LABEL_LENGTH) {
          throw new GraphQLError(`excludeLabelName exceeds maximum length of ${MAX_LABEL_LENGTH}`, { extensions: { code: "BAD_USER_INPUT" } });
        }
        const excludeClause = { labels: { none: { label: { name: trimmedExclude } } } };
        where.AND = where.AND
          ? [...(Array.isArray(where.AND) ? where.AND : [where.AND]), excludeClause]
          : [excludeClause];
      }

      if (projectId) {
        where.projectId = projectId;
      }

      if (assigneeLogin) {
        where.assignee = {
          login: assigneeLogin,
        };
      }

      if (isBlocked === true || isBlocked === false) {
        // Blocked = an open blocker OR an unexpired time block. Combined via AND
        // so it never clobbers other top-level OR/AND clauses.
        const now = new Date();
        const blockedClauses: Prisma.TicketWhereInput[] = isBlocked
          ? [
              {
                OR: [
                  { blockedBy: { some: { blocker: { state: { not: "CLOSED" } } } } },
                  { blockedUntil: { gt: now } },
                ],
              },
            ]
          : [
              { blockedBy: { none: { blocker: { state: { not: "CLOSED" } } } } },
              { OR: [{ blockedUntil: null }, { blockedUntil: { lte: now } }] },
            ];
        where.AND = where.AND
          ? [...(Array.isArray(where.AND) ? where.AND : [where.AND]), ...blockedClauses]
          : blockedClauses;
      }

      const queryArgs: Prisma.TicketFindManyArgs = {
        where,
        take: first + 1,
        // CLOSED tickets sort by updatedAt (proxy for closedAt since Prisma's
        // @updatedAt stamps the close transition); all others sort by createdAt.
        // Both use newest-first with id tie-breaking for stable pagination.
        orderBy: state === "CLOSED"
          ? [{ updatedAt: "desc" }, { id: "asc" }]
          : [{ createdAt: "desc" }, { id: "asc" }],
      };

      if (after) {
        queryArgs.cursor = { id: after };
        queryArgs.skip = 1;
      }

      let tickets: Ticket[];
      let totalCount: number;
      try {
        [tickets, totalCount] = await Promise.all([
          prisma.ticket.findMany(queryArgs),
          prisma.ticket.count({ where }),
        ]);
      } catch (error) {
        console.error("tickets query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to query tickets", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }

      const hasNextPage = tickets.length > first;
      const edges = tickets.slice(0, first).map((ticket: Ticket) => ({
        cursor: ticket.id,
        node: ticket,
      }));

      return {
        edges,
        pageInfo: {
          hasNextPage,
          endCursor: edges.length > 0 ? edges[edges.length - 1].cursor : null,
        },
        totalCount,
      };
    },

    labels: async (_: unknown, __: unknown, { prisma }: Context) => {
      return prisma.label.findMany({ orderBy: { name: "asc" } });
    },
  },

  Mutation: {
    createTicket: async (
      _: unknown,
      { input }: {
        input: {
          title: string;
          description?: string;
          acceptanceCriteria?: string;
          labelIds?: string[];
          assigneeId?: string;
          projectId: string;
          storyPoints?: number;
          priority?: string;
        };
      },
      context: Context
    ) => {
      requireAuth(context);
      const { prisma } = context;
      const { title, description, acceptanceCriteria, labelIds, assigneeId, projectId, storyPoints, priority } = input;

      if (priority && !VALID_PRIORITIES.has(priority)) {
        throw new GraphQLError(`Invalid priority: ${priority}. Must be one of: ${[...VALID_PRIORITIES].join(", ")}`, {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }

      const MAX_RETRIES = 3;
      for (let attempt = 0; attempt < MAX_RETRIES; attempt++) {
        try {
          return await prisma.$transaction(async (tx) => {
            const project = await tx.project.findUnique({ where: { id: projectId } });
            if (!project) {
              throw new GraphQLError("Project not found", {
                extensions: { code: "NOT_FOUND" },
              });
            }

            // Assign next sequential number within the project
            const lastTicket = await tx.ticket.findFirst({
              where: { projectId },
              orderBy: { number: "desc" },
              select: { number: true },
            });
            const nextNumber = (lastTicket?.number ?? 0) + 1;

            const data: Prisma.TicketCreateInput = {
              number: nextNumber,
              title,
              description: description ?? null,
              acceptanceCriteria: acceptanceCriteria ?? null,
              storyPoints: storyPoints ?? null,
              priority: priority ?? "MEDIUM",
              project: { connect: { id: projectId } },
            };

            if (assigneeId) {
              data.assignee = { connect: { id: assigneeId } };
            }

            if (labelIds && labelIds.length > 0) {
              data.labels = {
                create: labelIds.map((labelId: string) => ({
                  label: { connect: { id: labelId } },
                })),
              };
            }

            return tx.ticket.create({ data });
          });
        } catch (error: unknown) {
          if (error instanceof GraphQLError) throw error;
          // Retry on unique constraint violation (concurrent number assignment)
          // or write conflict / deadlock (P2034 — SQLite serialization failure).
          // Guard with instanceof to avoid retrying non-Prisma errors that happen
          // to have a .code property (e.g. Node.js SystemError).
          if (error instanceof Prisma.PrismaClientKnownRequestError) {
            if (
              (error.code === "P2002" || error.code === "P2034") &&
              attempt < MAX_RETRIES - 1
            ) {
              continue;
            }
            console.error("createTicket failed", {
              projectId,
              attempt,
              code: error.code,
              meta: error.meta,
              error: error.message,
              stack: error.stack,
            });
          } else {
            console.error("createTicket failed", {
              projectId,
              attempt,
              error: error instanceof Error ? error.message : String(error),
              stack: error instanceof Error ? error.stack : undefined,
            });
          }
          throw new GraphQLError("Failed to create ticket", {
            extensions: { code: "INTERNAL_SERVER_ERROR" },
          });
        }
      }
      // Unreachable, but satisfies TypeScript
      throw new GraphQLError("Failed to create ticket after retries", {
        extensions: { code: "INTERNAL_SERVER_ERROR" },
      });
    },

    updateTicket: async (
      _: unknown,
      { id, input }: {
        id: string;
        input: {
          title?: string;
          description?: string;
          acceptanceCriteria?: string;
          storyPoints?: number;
          priority?: string;
        };
      },
      context: Context
    ) => {
      requireAuth(context);
      const { prisma } = context;
      if (input.priority && !VALID_PRIORITIES.has(input.priority)) {
        throw new GraphQLError(`Invalid priority: ${input.priority}. Must be one of: ${[...VALID_PRIORITIES].join(", ")}`, {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }

      try {
        const existing = await prisma.ticket.findUnique({ where: { id } });
        if (!existing) {
          throw new GraphQLError("Ticket not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        const data: Prisma.TicketUpdateInput = {};

        if (input.title !== undefined) data.title = input.title;
        if (input.description !== undefined) data.description = input.description;
        if (input.acceptanceCriteria !== undefined) data.acceptanceCriteria = input.acceptanceCriteria;
        if (input.storyPoints !== undefined) data.storyPoints = input.storyPoints;
        if (input.priority !== undefined) data.priority = input.priority;

        return await prisma.ticket.update({
          where: { id },
          data,
        });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to update ticket:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to update ticket", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    createLabel: async (
      _: unknown,
      { name, color }: { name: string; color: string },
      context: Context
    ) => {
      requireAuth(context);
      const { prisma } = context;
      if (!/^#[0-9a-fA-F]{6}$/.test(color)) {
        throw new GraphQLError(`Invalid color: ${color}. Must be a hex color (e.g. #ff0000)`, {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }
      try {
        return await prisma.label.create({ data: { name, color } });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        if (error instanceof Prisma.PrismaClientKnownRequestError && error.code === "P2002") {
          throw new GraphQLError("A label with that name already exists", {
            extensions: { code: "CONFLICT" },
          });
        }
        console.error("Failed to create label:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to create label", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    addLabel: async (
      _: unknown,
      { ticketId, labelId }: { ticketId: string; labelId: string },
      context: Context
    ) => {
      requireAuth(context);
      const { prisma } = context;
      try {
        const ticket = await prisma.ticket.findUnique({ where: { id: ticketId } });
        if (!ticket) {
          throw new GraphQLError("Ticket not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        const label = await prisma.label.findUnique({ where: { id: labelId } });
        if (!label) {
          throw new GraphQLError("Label not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        await prisma.ticketLabel.create({
          data: { ticketId, labelId },
        });
        return ticket;
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        if (error instanceof Prisma.PrismaClientKnownRequestError && error.code === "P2002") {
          throw new GraphQLError("Label is already on this ticket", {
            extensions: { code: "CONFLICT" },
          });
        }
        console.error("Failed to add label:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to add label", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    removeLabel: async (
      _: unknown,
      { ticketId, labelId }: { ticketId: string; labelId: string },
      context: Context
    ) => {
      requireAuth(context);
      const { prisma } = context;
      try {
        const ticket = await prisma.ticket.findUnique({ where: { id: ticketId } });
        if (!ticket) {
          throw new GraphQLError("Ticket not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        const existing = await prisma.ticketLabel.findUnique({
          where: { ticketId_labelId: { ticketId, labelId } },
        });
        if (!existing) {
          throw new GraphQLError("Label is not on ticket", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        await prisma.ticketLabel.delete({
          where: { ticketId_labelId: { ticketId, labelId } },
        });
        return ticket;
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to remove label:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to remove label", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    assignTicket: async (
      _: unknown,
      { ticketId, userId }: { ticketId: string; userId: string },
      context: Context
    ) => {
      requireAuth(context);
      const { prisma } = context;
      try {
        const ticket = await prisma.ticket.findUnique({ where: { id: ticketId } });
        if (!ticket) {
          throw new GraphQLError("Ticket not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }
        const user = await prisma.user.findUnique({ where: { id: userId } });
        if (!user) {
          throw new GraphQLError("User not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }
        return await prisma.ticket.update({
          where: { id: ticketId },
          data: { assigneeId: userId },
        });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        if (error instanceof Prisma.PrismaClientKnownRequestError && error.code === "P2003") {
          throw new GraphQLError("User not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }
        console.error("Failed to assign ticket:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to assign ticket", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    unassignTicket: async (
      _: unknown,
      { ticketId }: { ticketId: string },
      context: Context
    ) => {
      requireAuth(context);
      const { prisma } = context;
      try {
        const ticket = await prisma.ticket.findUnique({ where: { id: ticketId } });
        if (!ticket) {
          throw new GraphQLError("Ticket not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }
        return await prisma.ticket.update({
          where: { id: ticketId },
          data: { assigneeId: null },
        });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to unassign ticket:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to unassign ticket", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    transitionTicket: async (
      _: unknown,
      { id, to }: { id: string; to: string },
      context: Context
    ) => {
      requireAuth(context);
      const { prisma } = context;
      try {
        return await prisma.$transaction(async (tx) => {
          const ticket = await tx.ticket.findUnique({ where: { id } });
          if (!ticket) {
            throw new GraphQLError("Ticket not found", {
              extensions: { code: "NOT_FOUND" },
            });
          }

          const transition = validateTransition(ticket.state, to);
          if (!transition.valid) {
            throw new GraphQLError(`Invalid transition: ${transition.error}`, {
              extensions: { code: "BAD_USER_INPUT" },
            });
          }

          if (to === "IN_PROGRESS") {
            const guard = await checkBlockerGuard(id, tx as unknown as PrismaClient, ticket);
            if (!guard.allowed) {
              throw new GraphQLError(guard.error!, {
                extensions: { code: "BAD_USER_INPUT" },
              });
            }
          }

          return tx.ticket.update({
            where: { id },
            data: { state: to },
          });
        });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to transition ticket:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to transition ticket", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    addBlockRelation: async (
      _: unknown,
      { blockerId, blockedId }: { blockerId: string; blockedId: string },
      context: Context
    ) => {
      requireAuth(context);
      const { prisma } = context;
      if (blockerId === blockedId) {
        throw new GraphQLError("A ticket cannot block itself", {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }

      try {
        const blocker = await prisma.ticket.findUnique({ where: { id: blockerId } });
        if (!blocker) {
          throw new GraphQLError("Blocker ticket not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        const blocked = await prisma.ticket.findUnique({ where: { id: blockedId } });
        if (!blocked) {
          throw new GraphQLError("Blocked ticket not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        await prisma.blockRelation.upsert({
          where: { blockerId_blockedId: { blockerId, blockedId } },
          create: { blockerId, blockedId },
          update: {},
        });

        return blocked;
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to add block relation:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to add block relation", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    removeBlockRelation: async (
      _: unknown,
      { blockerId, blockedId }: { blockerId: string; blockedId: string },
      context: Context
    ) => {
      requireAuth(context);
      const { prisma } = context;
      try {
        const existing = await prisma.blockRelation.findUnique({
          where: { blockerId_blockedId: { blockerId, blockedId } },
        });
        if (!existing) {
          throw new GraphQLError("Block relation not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        await prisma.blockRelation.delete({
          where: { blockerId_blockedId: { blockerId, blockedId } },
        });

        return await prisma.ticket.findUniqueOrThrow({ where: { id: blockedId } });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to remove block relation:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to remove block relation", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    setTicketBlockedUntil: async (
      _: unknown,
      { id, until, reason }: { id: string; until: string; reason?: string | null },
      context: Context
    ) => {
      const user = requireAuth(context);
      const now = new Date();
      const { instant, zone } = parseBlockedUntil(until, now);

      const cleanReason = sanitizeBlockReason(reason);
      if (cleanReason && cleanReason.length > MAX_BLOCK_REASON_LENGTH) {
        throw new GraphQLError(`Reason must be at most ${MAX_BLOCK_REASON_LENGTH} characters`, {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }

      try {
        return await context.prisma.$transaction(async (tx) => {
          const ticket = await tx.ticket.findUnique({ where: { id } });
          if (!ticket) {
            throw new GraphQLError("Ticket not found", {
              extensions: { code: "NOT_FOUND" },
            });
          }

          let body = `Time block set: blocked until ${formatUtc(instant)}`;
          if (zone !== "UTC") body += ` (${formatInZone(instant, zone)})`;
          body += ".";
          if (ticket.blockedUntil) {
            body += isTimeBlocked(ticket.blockedUntil, now)
              ? ` Replaces the block until ${formatUtc(ticket.blockedUntil)}.`
              : ` Replaces the block which expired at ${formatUtc(ticket.blockedUntil)}.`;
          }
          if (cleanReason) body += ` Reason: ${markdownCodeSpan(cleanReason)}`;

          const updated = await tx.ticket.update({
            where: { id },
            data: { blockedUntil: instant, blockedUntilZone: zone, blockedUntilReason: cleanReason },
          });
          await tx.comment.create({ data: { ticketId: id, body, authorId: user.id } });
          return updated;
        });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to set time block:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to set time block", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    clearTicketBlockedUntil: async (
      _: unknown,
      { id }: { id: string },
      context: Context
    ) => {
      const user = requireAuth(context);
      try {
        return await context.prisma.$transaction(async (tx) => {
          const ticket = await tx.ticket.findUnique({ where: { id } });
          if (!ticket) {
            throw new GraphQLError("Ticket not found", {
              extensions: { code: "NOT_FOUND" },
            });
          }
          if (!ticket.blockedUntil) return ticket;

          const body = isTimeBlocked(ticket.blockedUntil)
            ? `Time block cleared (was until ${formatUtc(ticket.blockedUntil)})`
            : `Time block cleared (it had expired at ${formatUtc(ticket.blockedUntil)})`;

          const updated = await tx.ticket.update({
            where: { id },
            data: { blockedUntil: null, blockedUntilZone: null, blockedUntilReason: null },
          });
          await tx.comment.create({ data: { ticketId: id, body, authorId: user.id } });
          return updated;
        });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to clear time block:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to clear time block", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    addComment: async (
      _: unknown,
      { ticketId, body }: { ticketId: string; body: string },
      context: Context
    ) => {
      const user = requireAuth(context);
      if (!body.trim()) {
        throw new GraphQLError("Comment body cannot be empty", {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }

      try {
        const ticket = await context.prisma.ticket.findUnique({ where: { id: ticketId } });
        if (!ticket) {
          throw new GraphQLError("Ticket not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        return await context.prisma.comment.create({
          data: { ticketId, body, authorId: user.id },
          include: { author: true },
        });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to add comment:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to add comment", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    updateComment: async (
      _: unknown,
      { id, body }: { id: string; body: string },
      context: Context
    ) => {
      const user = requireAuth(context);
      if (!body.trim()) {
        throw new GraphQLError("Comment body cannot be empty", {
          extensions: { code: "BAD_USER_INPUT" },
        });
      }

      try {
        const existing = await context.prisma.comment.findUnique({ where: { id } });
        if (!existing) {
          throw new GraphQLError("Comment not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        if (existing.authorId !== user.id) {
          throw new GraphQLError("You can only edit your own comments", {
            extensions: { code: "FORBIDDEN" },
          });
        }

        return await context.prisma.comment.update({
          where: { id },
          data: { body },
          include: { author: true },
        });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to update comment:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to update comment", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    deleteComment: async (
      _: unknown,
      { id }: { id: string },
      context: Context
    ) => {
      const user = requireAuth(context);

      try {
        const existing = await context.prisma.comment.findUnique({
          where: { id },
          include: { author: true },
        });
        if (!existing) {
          throw new GraphQLError("Comment not found", {
            extensions: { code: "NOT_FOUND" },
          });
        }

        if (existing.authorId !== user.id) {
          throw new GraphQLError("You can only delete your own comments", {
            extensions: { code: "FORBIDDEN" },
          });
        }

        await context.prisma.comment.delete({ where: { id } });
        return existing;
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to delete comment:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to delete comment", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    deleteLabel: async (
      _: unknown,
      { id }: { id: string },
      context: Context
    ) => {
      // Labels are global resources; no per-user ownership check needed
      requireAuth(context);
      const { prisma } = context;

      try {
        return await prisma.$transaction(async (tx) => {
          const existing = await tx.label.findUnique({ where: { id } });
          if (!existing) {
            throw new GraphQLError("Label not found", {
              extensions: { code: "NOT_FOUND" },
            });
          }

          await tx.ticketLabel.deleteMany({ where: { labelId: id } });
          await tx.label.delete({ where: { id } });
          return existing;
        });
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("Failed to delete label:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to delete label", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },
  },

  Comment: {
    author: async (parent: Comment, _: unknown, { loaders }: Context) => {
      try {
        return await loaders.assigneeByUserId.load(parent.authorId);
      } catch (error) {
        console.error("comment author query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to load comment author", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },
  },

  Ticket: {
    project: async (parent: Ticket, _: unknown, { loaders }: Context) => {
      try {
        const project = await loaders.projectByProjectId.load(parent.projectId);
        if (!project) {
          throw new GraphQLError("Project not found for ticket", {
            extensions: { code: "NOT_FOUND" },
          });
        }
        return project;
      } catch (error) {
        if (error instanceof GraphQLError) throw error;
        console.error("ticket project query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to load project", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    labels: async (parent: Ticket, _: unknown, { loaders }: Context) => {
      try {
        return await loaders.labelsByTicketId.load(parent.id);
      } catch (error) {
        console.error("ticket labels query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to load labels", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    comments: async (parent: Ticket, _: unknown, { loaders }: Context) => {
      try {
        return await loaders.commentsByTicketId.load(parent.id);
      } catch (error) {
        console.error("ticket comments query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to load comments", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    assignee: async (parent: Ticket, _: unknown, { loaders }: Context) => {
      if (!parent.assigneeId) return null;
      try {
        return await loaders.assigneeByUserId.load(parent.assigneeId);
      } catch (error) {
        console.error("ticket assignee query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to load assignee", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    blocks: async (parent: Ticket, _: unknown, { loaders }: Context) => {
      try {
        return await loaders.blocksByTicketId.load(parent.id);
      } catch (error) {
        console.error("ticket blocks query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to load blocked tickets", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    blockedBy: async (parent: Ticket, _: unknown, { loaders }: Context) => {
      try {
        return await loaders.blockedByTicketId.load(parent.id);
      } catch (error) {
        console.error("ticket blockedBy query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to load blocking tickets", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },

    isTimeBlocked: (parent: Ticket) => isTimeBlocked(parent.blockedUntil),

    isBlocked: async (parent: Ticket, _: unknown, { loaders }: Context) => {
      if (isTimeBlocked(parent.blockedUntil)) return true;
      try {
        // The loader only returns blockers that are not CLOSED.
        const blockers = await loaders.blockedByTicketId.load(parent.id);
        return blockers.length > 0;
      } catch (error) {
        console.error("ticket isBlocked query failed:", error instanceof Error ? error.message : String(error));
        throw new GraphQLError("Failed to load blocking tickets", {
          extensions: { code: "INTERNAL_SERVER_ERROR" },
        });
      }
    },
  },
};
