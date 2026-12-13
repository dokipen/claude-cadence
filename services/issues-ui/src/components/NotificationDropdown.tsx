import { useState, useRef, useEffect } from "react";
import { Link } from "react-router";
import type { AgentSession } from "../hooks/useAllSessions";
import { useTicketByNumber } from "../hooks/useTicketByNumber";
import { useSessionPromptContext } from "../hooks/useSessionPromptContext";
import { sendSessionInput } from "../api/agentHubClient";
import layoutStyles from "../styles/layout.module.css";
import { parseSessionName, stripProjectPrefix } from "../utils/sessionName";

interface NotificationDropdownProps {
  waitingSessions: AgentSession[];
  projectId: string | undefined;
  projectName: string | null;
}

function formatIdleDuration(idleSince: string | undefined): string {
  if (!idleSince) return "";
  const seconds = Math.floor((Date.now() - new Date(idleSince).getTime()) / 1000);
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes}m`;
  const hours = Math.floor(minutes / 60);
  return `${hours}h ${minutes % 60}m`;
}

// Prefer the shared parser; fall back to any name ending with -N (e.g. tester-42).
// If no real ticket exists for the extracted number, useTicketByNumber returns null
// and the UI falls back to displaying the session name — so over-matching is safe.
function parseTicketRef(sessionName: string): { projectId?: string; ticketNumber?: number } {
  const parsed = parseSessionName(sessionName);
  if (parsed.ticketNumber !== undefined) return parsed;
  const match = sessionName.match(/-(\d+)$/);
  return { projectId: parsed.projectId, ticketNumber: match ? parseInt(match[1], 10) : undefined };
}

function parseSelectPrompt(context: string): { question: string; options: string[]; currentIndex: number } {
  const lines = context.split("\n").filter((l) => l.trim());
  const questionIdx = lines.findIndex((l) => l.trimStart().startsWith("?"));
  const optionLines = lines.slice(questionIdx + 1);
  const options = optionLines.map((l) => l.replace(/^[\s❯]+/, "").trim()).filter(Boolean);
  const currentIndex = optionLines.findIndex((l) => l.includes("❯"));
  const safeCurrentIndex = currentIndex === -1 ? 0 : currentIndex;
  const question = questionIdx >= 0 ? lines[questionIdx].replace(/^\?+\s*/, "") : "";
  return { question, options, currentIndex: safeCurrentIndex };
}

interface NotificationItemProps {
  ws: AgentSession;
  projectId: string | undefined;
  projectName: string | null;
  onClose: () => void;
}

function NotificationItem({ ws, projectId, projectName, onClose }: NotificationItemProps) {
  const [sent, setSent] = useState(false);
  const [textInput, setTextInput] = useState("");
  const [error, setError] = useState<string | null>(null);
  const sentTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  const parsedName = parseTicketRef(ws.session.name);
  const { ticket } = useTicketByNumber(parsedName.projectId ?? projectId, parsedName.ticketNumber);

  const linkTo = `/agents?session=${encodeURIComponent(ws.agentName)}:${encodeURIComponent(ws.session.id)}`;

  // The bulk session list is metadata-only (#685): fetch the prompt payload
  // per waiting session. idleSince changes whenever a new prompt appears, which
  // triggers a refetch.
  const prompt = useSessionPromptContext(
    ws.agentName,
    ws.session.id,
    ws.session.waitingForInput,
    ws.session.idleSince,
  );
  const promptContext = prompt.promptContext ?? "";
  const promptType = prompt.promptType ?? "";

  useEffect(() => {
    return () => {
      if (sentTimerRef.current) clearTimeout(sentTimerRef.current);
    };
  }, []);

  async function handleSend(text: string) {
    setError(null);
    try {
      await sendSessionInput(ws.agentName, ws.session.id, text);
      setSent(true);
      if (sentTimerRef.current) clearTimeout(sentTimerRef.current);
      sentTimerRef.current = setTimeout(() => setSent(false), 1000);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to send");
    }
  }

  function buildSelectInput(targetIndex: number): string {
    const { currentIndex: safeCurrentIndex, options } = parseSelectPrompt(promptContext);
    const delta = targetIndex - safeCurrentIndex;
    if (delta === 0) return "\r";
    const key = delta > 0 ? "\x1b[B" : "\x1b[A";
    const cappedAbs = Math.min(Math.abs(delta), options.length - 1);
    return key.repeat(cappedAbs) + "\r";
  }

  // Link covers only the header row — controls are siblings, not children of <a>,
  // avoiding invalid nested interactive content that causes browsers to fire navigation
  // even when stopPropagation is called on button clicks.
  return (
    <div className={layoutStyles.notificationItem} data-testid="notification-item">
      <Link
        to={linkTo}
        className={layoutStyles.notificationItemLink}
        onClick={onClose}
        data-testid="notification-item-link"
      >
        <div className={layoutStyles.notificationItemTitleRow}>
          {projectName && (
            <span className={layoutStyles.notificationProjectBadge}>
              {projectName}
            </span>
          )}
          <span
            className={layoutStyles.notificationTicketTitle}
            title={ticket ? `#${ticket.number} ${ticket.title}` : stripProjectPrefix(ws.session.name)}
          >
            {ticket ? `#${ticket.number} ${ticket.title}` : stripProjectPrefix(ws.session.name)}
          </span>
        </div>
        <div className={layoutStyles.notificationItemMetaRow}>
          <span className={layoutStyles.notificationSessionName}>
            {stripProjectPrefix(ws.session.name)}
          </span>
          <span className={layoutStyles.notificationAgent}>
            {ws.agentName}
          </span>
          {ws.session.idleSince && (
            <span className={layoutStyles.notificationIdle}>
              {formatIdleDuration(ws.session.idleSince)}
            </span>
          )}
        </div>
      </Link>
      {prompt.loading && (
        <div className={layoutStyles.notificationPromptLoading} data-testid="prompt-loading">
          Loading prompt…
        </div>
      )}
      {promptContext && (
        <pre className={layoutStyles.notificationPromptText}>
          {promptContext}
        </pre>
      )}
      {!prompt.loading && promptType === "yesno" && (
        <div className={layoutStyles.notificationControlsRow}>
          <button
            className={`${layoutStyles.notificationControlBtn} ${layoutStyles.notificationControlBtnPrimary}`}
            disabled={sent}
            onClick={() => void handleSend("y\r")}
            data-testid="btn-yes"
          >
            {sent ? "Sent" : "Yes"}
          </button>
          <button
            className={layoutStyles.notificationControlBtn}
            disabled={sent}
            onClick={() => void handleSend("n\r")}
            data-testid="btn-no"
          >
            {sent ? "Sent" : "No"}
          </button>
        </div>
      )}
      {!prompt.loading && promptType === "select" && (
        <div className={layoutStyles.notificationControlsRow}>
          {parseSelectPrompt(promptContext).options.map((option, idx) => (
            <button
              key={idx}
              className={layoutStyles.notificationControlBtn}
              disabled={sent}
              onClick={() => void handleSend(buildSelectInput(idx))}
              data-testid={`btn-option-${idx}`}
            >
              {sent ? "Sent" : option}
            </button>
          ))}
        </div>
      )}
      {!prompt.loading && (promptType === "text" || promptType === "shell" || promptType === "") && (
        <div className={layoutStyles.notificationInputRow}>
          <input
            className={layoutStyles.notificationTextInput}
            type="text"
            value={textInput}
            disabled={sent}
            onChange={(e) => { setTextInput(e.target.value); setError(null); }}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                void handleSend(textInput + "\r");
                setTextInput("");
              }
            }}
            data-testid="text-input"
          />
          <button
            className={layoutStyles.notificationControlBtn}
            disabled={sent}
            onClick={() => {
              void handleSend(textInput + "\r");
              setTextInput("");
            }}
            data-testid="btn-send"
          >
            {sent ? "Sent" : "Send"}
          </button>
        </div>
      )}
      {error && (
        <div className={layoutStyles.notificationError} data-testid="send-error">
          {error}
        </div>
      )}
    </div>
  );
}

export function NotificationDropdown({ waitingSessions, projectId, projectName }: NotificationDropdownProps) {
  const [open, setOpen] = useState(false);
  const dropdownRef = useRef<HTMLDivElement>(null);

  // Close on outside click
  useEffect(() => {
    if (!open) return;
    const handler = (e: MouseEvent) => {
      if (dropdownRef.current && !dropdownRef.current.contains(e.target as Node)) {
        setOpen(false);
      }
    };
    document.addEventListener("mousedown", handler);
    return () => document.removeEventListener("mousedown", handler);
  }, [open]);

  if (waitingSessions.length === 0) return null;

  return (
    <div className={layoutStyles.notificationWrapper} ref={dropdownRef}>
      <button
        className={layoutStyles.notificationTrigger}
        onClick={() => setOpen(!open)}
        data-testid="notification-trigger"
        aria-label={`${waitingSessions.length} sessions waiting for input`}
      >
        <span className={layoutStyles.notificationBadge} data-testid="notification-badge">
          {waitingSessions.length > 99 ? "99+" : waitingSessions.length}
        </span>
      </button>
      {open && (
        <div className={layoutStyles.notificationDropdown} data-testid="notification-dropdown">
          <div className={layoutStyles.notificationHeader}>
            Waiting for input
          </div>
          {waitingSessions.map((ws) => (
            <NotificationItem
              key={`${ws.agentName}:${ws.session.id}`}
              ws={ws}
              projectId={projectId}
              projectName={projectName}
              onClose={() => setOpen(false)}
            />
          ))}
        </div>
      )}
    </div>
  );
}
