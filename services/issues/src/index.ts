import { ApolloServer } from "@apollo/server";
import { startStandaloneServer } from "@apollo/server/standalone";
import { PrismaClient } from "@prisma/client";
import { DateTimeResolver } from "graphql-scalars";
import { typeDefs, resolvers } from "./schema/index.js";
import { createLoaders } from "./loaders.js";
import { buildAuthContext } from "./auth/context.js";
import { authGuardPlugin } from "./auth/guard.js";
import { rateLimitPlugin } from "./auth/rate-limit-plugin.js";
import { isProduction } from "./env.js";
import { startCleanupSchedule, type CleanupSchedule } from "./auth/cleanup.js";
import { formatError } from "./format-error.js";
import { installShutdownHandlers } from "./shutdown.js";

const prisma = new PrismaClient();

const server = new ApolloServer({
  typeDefs,
  resolvers: [
    ...resolvers,
    { DateTime: DateTimeResolver },
  ],
  introspection: !isProduction,
  plugins: [rateLimitPlugin(), authGuardPlugin()],
  formatError,
});

const port = parseInt(process.env.PORT || "4000", 10);

let cleanup: CleanupSchedule | undefined;
// Apollo's stop() throws while the server is still starting, so a signal that
// arrives before listen completes skips it (exiting ends the half-started server).
let started = false;

// Installed before the server listens, so a SIGTERM/SIGINT that arrives as soon as
// it is up (or reads "Server ready") is never left to Node's default action.
// startStandaloneServer adds Apollo's drain plugin, so server.stop() also closes
// the HTTP server (idle connections at once, in-flight requests drained).
installShutdownHandlers({
  steps: [
    () => cleanup?.stop(),
    async () => {
      if (started) await server.stop();
    },
    () => prisma.$disconnect(),
  ],
});

const { url } = await startStandaloneServer(server, {
  listen: { port },
  context: async ({ req }) => {
    const { currentUser } = await buildAuthContext(
      { headers: { authorization: req.headers.authorization } },
      prisma
    );
    // Only trust X-Forwarded-For when running behind a reverse proxy.
    // Set TRUST_PROXY=true when deployed behind Caddy/nginx.
    const trustProxy = process.env.TRUST_PROXY === "true";
    const forwarded = trustProxy ? req.headers["x-forwarded-for"] : undefined;
    const clientIp = typeof forwarded === "string"
      ? forwarded.split(",")[0].trim()
      : req.socket?.remoteAddress;
    return {
      prisma,
      loaders: createLoaders(prisma),
      currentUser,
      clientIp,
    };
  },
});

started = true;
cleanup = startCleanupSchedule(prisma);

console.log(`Server ready at ${url}`);
