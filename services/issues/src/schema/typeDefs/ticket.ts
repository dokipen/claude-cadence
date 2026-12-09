export const ticketTypeDefs = `
  scalar DateTime

  enum TicketState {
    BACKLOG
    REFINED
    IN_PROGRESS
    CLOSED
  }

  enum Priority {
    HIGHEST
    HIGH
    MEDIUM
    LOW
    LOWEST
  }

  type User {
    id: ID!
    githubId: Int!
    login: String!
    displayName: String!
    avatarUrl: String
    createdAt: DateTime!
    updatedAt: DateTime!
  }

  type Label {
    id: ID!
    name: String!
    color: String!
    createdAt: DateTime!
  }

  type Comment {
    id: ID!
    body: String!
    ticketId: ID!
    authorId: ID!
    author: User!
    createdAt: DateTime!
    updatedAt: DateTime!
  }

  type Ticket {
    id: ID!
    number: Int!
    title: String!
    description: String
    acceptanceCriteria: String
    state: TicketState!
    storyPoints: Int
    priority: Priority!
    assignee: User
    project: Project!
    labels: [Label!]!
    comments: [Comment!]!
    blocks: [Ticket!]!
    blockedBy: [Ticket!]!
    "UTC instant a time-based block ends; null when none. Stays set after it passes until cleared or replaced."
    blockedUntil: DateTime
    """
    Normalized zone the block was written in: an IANA name (America/New_York), UTC, or an offset (+02:00).
    Input is normalized (ET -> America/New_York, Z/GMT -> UTC). EST/EDT, CST/CDT, MST/MDT and PST/PDT
    also map to the region's IANA zone, not a fixed offset, so "10:00 EST" in July means 10:00 New York wall time.
    """
    blockedUntilZone: String
    blockedUntilReason: String
    "True while blockedUntil is set and now < blockedUntil (computed at read time)."
    isTimeBlocked: Boolean!
    "True when time-blocked or when any blockedBy ticket is not CLOSED."
    isBlocked: Boolean!
    createdAt: DateTime!
    updatedAt: DateTime!
  }

  type PageInfo {
    hasNextPage: Boolean!
    endCursor: String
  }

  type TicketEdge {
    cursor: String!
    node: Ticket!
  }

  type TicketConnection {
    edges: [TicketEdge!]!
    pageInfo: PageInfo!
    totalCount: Int!
  }

  input CreateTicketInput {
    title: String!
    description: String
    acceptanceCriteria: String
    labelIds: [ID!]
    assigneeId: ID
    projectId: ID!
    storyPoints: Int
    priority: Priority
  }

  input UpdateTicketInput {
    title: String
    description: String
    acceptanceCriteria: String
    storyPoints: Int
    priority: Priority
  }

  type Query {
    ticket(id: ID!): Ticket
    ticketByNumber(projectId: ID!, number: Int!): Ticket
    tickets(
      state: TicketState
      labelName: String @deprecated(reason: "Use labelNames instead.")
      "Filter by multiple label names (OR). Max 20 entries."
      labelNames: [String!]
      assigneeLogin: String
      "true: has an open blocker or an unexpired time block; false: neither."
      isBlocked: Boolean
      priority: Priority
      excludeLabelName: String
      excludePriority: Priority
      projectId: ID
      "Maximum number of tickets to return. Server-side cap: 100."
      first: Int
      "Cursor for forward pagination. Use the endCursor from a previous query's pageInfo."
      after: String
    ): TicketConnection!
    labels: [Label!]!
  }

  type Mutation {
    createTicket(input: CreateTicketInput!): Ticket!
    updateTicket(id: ID!, input: UpdateTicketInput!): Ticket!
    createLabel(name: String!, color: String!): Label!
    addLabel(ticketId: ID!, labelId: ID!): Ticket!
    removeLabel(ticketId: ID!, labelId: ID!): Ticket!
    assignTicket(ticketId: ID!, userId: ID!): Ticket!
    unassignTicket(ticketId: ID!): Ticket!
    transitionTicket(id: ID!, to: TicketState!): Ticket!
    addBlockRelation(blockerId: ID!, blockedId: ID!): Ticket!
    "Block the ticket until a time. until is parsed by the server: ISO 8601 with Z/offset, or 'YYYY-MM-DD HH:MM <zone>' (IANA, UTC, offset, ET/CT/MT/PT). Must be in the future. Replaces any existing time block and adds a comment."
    setTicketBlockedUntil(id: ID!, until: String!, reason: String): Ticket!
    "Remove the time block and add a comment. No-op (no comment) when none is set."
    clearTicketBlockedUntil(id: ID!): Ticket!
    removeBlockRelation(blockerId: ID!, blockedId: ID!): Ticket!
    addComment(ticketId: ID!, body: String!): Comment!
    updateComment(id: ID!, body: String!): Comment!
    deleteComment(id: ID!): Comment!
    deleteLabel(id: ID!): Label!
  }
`;
