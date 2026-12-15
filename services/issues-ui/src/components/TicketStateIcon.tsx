import type { TicketState } from "../types";
import { TICKET_STATE_LABELS } from "../utils/ticketState";
import styles from "../styles/agents.module.css";

const STATE_ICONS: Record<TicketState, { glyph: string; className: string }> = {
  BACKLOG: { glyph: "○", className: styles.ticketStateBacklog },
  REFINED: { glyph: "◆", className: styles.ticketStateRefined },
  IN_PROGRESS: { glyph: "▶", className: styles.ticketStateInProgress },
  CLOSED: { glyph: "✓", className: styles.ticketStateClosed },
};

/** Small badge for a ticket's state, coloured like the state badges on the ticket page. */
export function TicketStateIcon({ state }: { state: TicketState }) {
  const { glyph, className } = STATE_ICONS[state];
  const label = `Ticket state: ${TICKET_STATE_LABELS[state]}`;
  return (
    <span
      className={[styles.ticketStateIcon, className].filter(Boolean).join(" ")}
      role="img"
      aria-label={label}
      title={label}
      data-testid="ticket-state-icon"
      data-state={state}
    >
      {glyph}
    </span>
  );
}
