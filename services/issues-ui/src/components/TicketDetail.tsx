import { useState, useCallback, useId, type FormEvent } from "react";
import { useParams, Link, Navigate, useNavigate } from "react-router";
import { ConfirmDialog } from "./ConfirmDialog";
import { useTransitionTicket } from "../hooks/useTransitionTicket";
import { useTicket } from "../hooks/useTicket";
import { useProjects } from "../hooks/useProjects";
import { PriorityBadge } from "./PriorityBadge";
import { LabelBadge } from "./LabelBadge";
import { Markdown } from "./Markdown";
import { AnimatedCadenceIcon } from "./AnimatedCadenceIcon";
import { SessionOutputTooltip } from "./SessionOutputTooltip";
import { getActiveSessions } from "./TicketCard";
import { useTimeBlock } from "../hooks/useTimeBlock";
import { useTicketTimeBlock } from "../hooks/useTicketTimeBlock";
import { browserTimeZone, buildUntilInput, formatInstant, formatWallTime } from "../utils/timeBlock";
import type {
  Comment as CommentType,
  RelatedTicket,
  TicketState,
  ActiveSessionInfo,
  TicketDetail as TicketDetailType,
} from "../types";
import styles from "../styles/detail.module.css";
import { TICKET_STATE_LABELS } from "../utils/ticketState";

const STATE_LABELS: Record<TicketState, { label: string; className: string }> = {
  BACKLOG: { label: TICKET_STATE_LABELS.BACKLOG, className: styles.stateBacklog },
  REFINED: { label: TICKET_STATE_LABELS.REFINED, className: styles.stateRefined },
  IN_PROGRESS: { label: TICKET_STATE_LABELS.IN_PROGRESS, className: styles.stateInProgress },
  CLOSED: { label: TICKET_STATE_LABELS.CLOSED, className: styles.stateClosed },
};

function formatDate(iso: string): string {
  return new Date(iso).toLocaleDateString("en-US", {
    year: "numeric",
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

function CommentList({ comments }: { comments: CommentType[] }) {
  if (comments.length === 0) {
    return <p className={styles.emptyComments} data-testid="no-comments">No comments yet.</p>;
  }

  return (
    <div className={styles.commentList} data-testid="detail-comments">
      {comments.map((comment) => (
        <div key={comment.id} className={styles.comment} data-testid="comment">
          <div className={styles.commentHeader}>
            {comment.author.avatarUrl?.startsWith("https://") ? (
              <img
                src={comment.author.avatarUrl}
                alt={comment.author.login}
                className={styles.commentAvatar}
              />
            ) : (
              <span className={styles.commentAvatarFallback}>
                {comment.author.login[0].toUpperCase()}
              </span>
            )}
            <span className={styles.commentAuthor}>{comment.author.displayName || comment.author.login}</span>
            <span className={styles.commentDate}>{formatDate(comment.createdAt)}</span>
          </div>
          <div className={styles.commentBody} data-testid="comment-body"><Markdown>{comment.body}</Markdown></div>
        </div>
      ))}
    </div>
  );
}

function BlockingList({
  tickets,
  label,
  testId,
}: {
  tickets: RelatedTicket[];
  label: string;
  testId: string;
}) {
  if (tickets.length === 0) return null;

  return (
    <div className={styles.section} data-testid={testId}>
      <h3 className={styles.sectionTitle}>{label}</h3>
      <div className={styles.blockingList}>
        {tickets.map((t) => {
          const stateConfig = STATE_LABELS[t.state];
          return (
            <Link
              key={t.id}
              to={`/ticket/${t.id}`}
              className={styles.blockingItem}
              data-testid="blocking-ticket"
            >
              <span className={styles.blockingNumber}>#{t.number}</span>
              <span className={styles.blockingTitle}>{t.title}</span>
              <span className={`${styles.stateBadge} ${stateConfig.className}`}>
                {stateConfig.label}
              </span>
            </Link>
          );
        })}
      </div>
    </div>
  );
}

const COMMON_ZONES = [
  "UTC",
  "America/New_York",
  "America/Chicago",
  "America/Denver",
  "America/Los_Angeles",
  "Europe/London",
];

export function TimeBlockSection({
  ticket,
  onChanged,
}: {
  ticket: TicketDetailType;
  onChanged: () => void;
}) {
  const { active, expired } = useTimeBlock(ticket.blockedUntil);
  const { setBlockedUntil, clearBlockedUntil, loading, error } = useTicketTimeBlock();
  const browserZone = browserTimeZone();
  const zones = [browserZone, ...COMMON_ZONES.filter((z) => z !== browserZone)];
  const [localTime, setLocalTime] = useState("");
  const [zone, setZone] = useState(browserZone);
  const [reason, setReason] = useState("");
  const idPrefix = useId();

  const handleSet = useCallback(
    async (e: FormEvent) => {
      e.preventDefault();
      if (!localTime) return;
      try {
        await setBlockedUntil(ticket.id, buildUntilInput(localTime, zone), reason);
        setLocalTime("");
        setReason("");
        onChanged();
      } catch {
        // error shown inline by the hook
      }
    },
    [localTime, zone, reason, ticket.id, setBlockedUntil, onChanged],
  );

  const handleClear = useCallback(async () => {
    try {
      await clearBlockedUntil(ticket.id);
      onChanged();
    } catch {
      // error shown inline by the hook
    }
  }, [ticket.id, clearBlockedUntil, onChanged]);

  return (
    <div className={`${styles.sidebarItem} ${styles.timeBlock}`} data-testid="detail-time-block">
      <span className={styles.sidebarLabel}>Time block</span>
      {ticket.blockedUntil && active && (
        <div className={styles.timeBlockStatus} data-testid="time-block-active">
          <span className={styles.timeBlockUntil}>
            Blocked until {formatInstant(ticket.blockedUntil)}
          </span>
          {ticket.blockedUntilZone && (
            <span className={styles.timeBlockMuted}>
              {" "}(set as {formatWallTime(ticket.blockedUntil, ticket.blockedUntilZone)})
            </span>
          )}
          {ticket.blockedUntilReason && (
            <div className={styles.timeBlockReason} data-testid="time-block-reason">
              {ticket.blockedUntilReason}
            </div>
          )}
        </div>
      )}
      {ticket.blockedUntil && expired && (
        <div className={styles.timeBlockStatus} data-testid="time-block-expired">
          <span className={styles.timeBlockMuted}>
            Time block expired {formatInstant(ticket.blockedUntil)}
          </span>
          {ticket.blockedUntilReason && (
            <div className={styles.timeBlockReason}>{ticket.blockedUntilReason}</div>
          )}
        </div>
      )}
      {ticket.blockedUntil && (active || expired) && (
        <div>
          <button
            type="button"
            className={styles.timeBlockButton}
            onClick={handleClear}
            disabled={loading}
            data-testid="time-block-clear"
          >
            Clear
          </button>
        </div>
      )}
      <form className={styles.timeBlockForm} onSubmit={handleSet} data-testid="time-block-form">
        <label className={styles.timeBlockField} htmlFor={`${idPrefix}-until`}>
          <span>Blocked until</span>
          <input
            id={`${idPrefix}-until`}
            type="datetime-local"
            value={localTime}
            onChange={(e) => setLocalTime(e.target.value)}
            required
            data-testid="time-block-until"
          />
        </label>
        <label className={styles.timeBlockField} htmlFor={`${idPrefix}-zone`}>
          <span>Time zone</span>
          <select
            id={`${idPrefix}-zone`}
            value={zone}
            onChange={(e) => setZone(e.target.value)}
            data-testid="time-block-zone"
          >
            {zones.map((z) => (
              <option key={z} value={z}>
                {z}
              </option>
            ))}
          </select>
        </label>
        <label className={styles.timeBlockField} htmlFor={`${idPrefix}-reason`}>
          <span>Reason (optional)</span>
          <input
            id={`${idPrefix}-reason`}
            type="text"
            value={reason}
            maxLength={500}
            onChange={(e) => setReason(e.target.value)}
            data-testid="time-block-reason-input"
          />
        </label>
        <button
          type="submit"
          className={styles.timeBlockButton}
          disabled={loading || !localTime}
          data-testid="time-block-set"
        >
          Set
        </button>
      </form>
      {error && (
        <div className={styles.timeBlockError} role="alert" data-testid="time-block-error">
          {error}
        </div>
      )}
    </div>
  );
}

interface TicketDetailProps {
  sessions?: ActiveSessionInfo[];
}

export function TicketDetail({ sessions = [] }: TicketDetailProps) {
  const { id } = useParams<{ id: string }>();
  const { ticket, loading, error, refetch } = useTicket(id);
  const { projects, loading: projectsLoading } = useProjects();

  const navigate = useNavigate();
  const { transition } = useTransitionTicket();
  const [confirmCloseOpen, setConfirmCloseOpen] = useState(false);

  const canClose = ticket?.state === "BACKLOG" || ticket?.state === "REFINED";

  const handleConfirmClose = useCallback(async () => {
    if (!ticket) return;
    setConfirmCloseOpen(false);
    try {
      await transition(ticket.id, "CLOSED");
      navigate(`/projects/${ticket.project.id}`);
    } catch {
      // error handled by hook
    }
  }, [transition, ticket, navigate]);

  if (loading) {
    return (
      <div className={styles.container}>
        <div className={styles.loading} data-testid="detail-loading">Loading ticket…</div>
      </div>
    );
  }

  if (error || !ticket) {
    return (
      <div className={styles.container}>
        <div className={styles.error} data-testid="detail-error">
          {error ? "Failed to load ticket" : "Ticket not found"}
        </div>
      </div>
    );
  }

  // Defense-in-depth: validate ticket's project against known projects list.
  // Allow rendering while projects are loading or empty to avoid flash redirects —
  // the project ID comes from the API so the risk during this window is minimal.
  const projectValid =
    projectsLoading ||
    projects.length === 0 ||
    projects.some((p) => p.id === ticket.project.id);
  if (!projectValid) {
    return <Navigate to="/" replace />;
  }

  const stateConfig = STATE_LABELS[ticket.state];
  const activeSessions = getActiveSessions(
    sessions,
    ticket.number,
    ticket.project.id,
    projects.find((p) => p.id === ticket.project.id)?.repository,
  );
  const displaySessions = activeSessions.filter(s => s.sessionId && s.agentName);

  return (
    <div className={styles.container} data-testid="ticket-detail">
      <Link to={`/projects/${ticket.project.id}`} className={styles.backLink} data-testid="back-link">
        &larr; Back to board
      </Link>

      <div className={styles.header}>
        <div className={styles.ticketNumber} data-testid="detail-number">#{ticket.number}</div>
        <div className={styles.titleRow}>
          <h1 className={styles.title} data-testid="detail-title">{ticket.title}</h1>
          {displaySessions.length > 0 && (
            <span className={styles.titleIcons} data-testid="detail-active-session-icons">
              {displaySessions.map((s) => (
                <SessionOutputTooltip key={s.sessionId} session={s}>
                  <AnimatedCadenceIcon width={20} height={20} />
                </SessionOutputTooltip>
              ))}
            </span>
          )}
        </div>
        <div className={styles.meta}>
          <span
            className={`${styles.stateBadge} ${stateConfig.className}`}
            data-testid="detail-state"
          >
            {stateConfig.label}
          </span>
          <PriorityBadge priority={ticket.priority} />
        </div>
        {canClose && (
          <div className={styles.headerActions}>
            <button
              type="button"
              className={styles.closeTicketButton}
              onClick={() => setConfirmCloseOpen(true)}
              data-testid="detail-close-button"
            >
              Close ticket
            </button>
          </div>
        )}
      </div>

      <div className={styles.sidebar}>
        <div className={styles.sidebarItem}>
          <span className={styles.sidebarLabel}>Assignee</span>
          <span className={styles.sidebarValue} data-testid="detail-assignee">
            {ticket.assignee ? (
              <span className={styles.assigneeDisplay}>
                {ticket.assignee.avatarUrl?.startsWith("https://") ? (
                  <img
                    src={ticket.assignee.avatarUrl}
                    alt={ticket.assignee.login}
                    className={styles.assigneeAvatar}
                  />
                ) : (
                  <span className={styles.assigneeAvatarFallback}>
                    {ticket.assignee.login[0].toUpperCase()}
                  </span>
                )}
                {ticket.assignee.displayName || ticket.assignee.login}
              </span>
            ) : (
              <span className={styles.sidebarNone}>Unassigned</span>
            )}
          </span>
        </div>
        <div className={styles.sidebarItem}>
          <span className={styles.sidebarLabel}>Story Points</span>
          <span className={styles.sidebarValue} data-testid="detail-story-points">
            {ticket.storyPoints != null ? ticket.storyPoints : (
              <span className={styles.sidebarNone}>—</span>
            )}
          </span>
        </div>
        <div className={styles.sidebarItem}>
          <span className={styles.sidebarLabel}>Labels</span>
          <span className={styles.sidebarValue} data-testid="detail-labels">
            {ticket.labels.length > 0 ? (
              <span className={styles.labelsRow}>
                {ticket.labels.map((label) => (
                  <LabelBadge key={label.id} label={label} />
                ))}
              </span>
            ) : (
              <span className={styles.sidebarNone}>None</span>
            )}
          </span>
        </div>
        <div className={styles.sidebarItem}>
          <span className={styles.sidebarLabel}>Created</span>
          <span className={styles.sidebarValue}>{formatDate(ticket.createdAt)}</span>
        </div>
        <TimeBlockSection ticket={ticket} onChanged={refetch} />
      </div>

      {ticket.description && (
        <div className={styles.section} data-testid="detail-description">
          <h3 className={styles.sectionTitle}>Description</h3>
          <div className={styles.body}><Markdown>{ticket.description}</Markdown></div>
        </div>
      )}

      {ticket.acceptanceCriteria && (
        <div className={styles.section} data-testid="detail-acceptance-criteria">
          <h3 className={styles.sectionTitle}>Acceptance Criteria</h3>
          <div className={styles.body}><Markdown>{ticket.acceptanceCriteria}</Markdown></div>
        </div>
      )}

      <BlockingList tickets={ticket.blockedBy} label="Blocked by" testId="detail-blocked-by" />
      <BlockingList tickets={ticket.blocks} label="Blocks" testId="detail-blocks" />

      <div className={styles.section}>
        <h3 className={styles.sectionTitle}>Comments</h3>
        <CommentList comments={ticket.comments} />
      </div>

      <ConfirmDialog
        open={confirmCloseOpen}
        title="Close ticket?"
        message={`Close #${ticket.number} — ${ticket.title}?`}
        confirmLabel="Close ticket"
        onConfirm={handleConfirmClose}
        onCancel={() => setConfirmCloseOpen(false)}
      />
    </div>
  );
}
