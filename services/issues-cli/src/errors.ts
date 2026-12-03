import chalk from "chalk";
// client.js must not import this module: that would be an import cycle.
import { isAuthError, is429Error, RefreshFailedError } from "./client.js";
import { messageWithNetworkDetail } from "./network.js";
import { describeRequestFailure, describeUnexpectedResponse, ERRORS_LISTED, isRequestError } from "./request-errors.js";
import { sanitizeServerText } from "./sanitize.js";

/** Longest message of the CLI's own printed; longer than server text, still bounded. */
const LOCAL_TEXT_MAX = 500;

export function handleError(error: unknown): never {
  if (error instanceof RefreshFailedError) {
    // Not an expired login (#812): its message already names the cause.
    console.error(chalk.red(`Error: ${error.message}`));
    console.error(chalk.yellow("This is not an expired login; your stored session was kept."));
    console.error(chalk.yellow("Try again, and check the network or the issues server if it keeps failing."));
  } else if (is429Error(error)) {
    console.error(chalk.red("Rate limit exceeded after retries"));
    console.error(chalk.yellow("The server is rate limiting requests. Please wait and try again."));
  } else if (isAuthError(error)) {
    // Keep this first line as is: the ticket watcher matches ^(Error: )?Authentication required.
    console.error(chalk.red("Error: Authentication required"));
    const rejection = (error as { refreshRejection?: unknown }).refreshRejection;
    if (typeof rejection === "string" && rejection) {
      console.error(chalk.yellow(`Refresh token rejected: ${sanitizeServerText(rejection)}`));
    }
    console.error(chalk.yellow("Your session has expired. Please re-authenticate:"));
    console.error(chalk.yellow("  issues auth login"));
  } else if (error instanceof Error) {
    const response = (error as { response?: { status?: unknown; errors?: unknown } }).response;
    const errors = Array.isArray(response?.errors) ? (response.errors as Array<{ message?: unknown } | null>) : [];
    if (errors.length > 0) {
      // Server text: sanitized and bounded (each message and the number of
      // them), since it reaches terminals, logs and agents.
      for (const err of errors.slice(0, ERRORS_LISTED)) {
        const message = typeof err?.message === "string" ? err.message : "unknown error";
        console.error(chalk.red(`Error: ${sanitizeServerText(message)}`));
      }
      if (errors.length > ERRORS_LISTED) {
        console.error(chalk.red(`and ${errors.length - ERRORS_LISTED} more`));
      }
    } else if (isRequestError(error) || describeUnexpectedResponse(error) !== null) {
      // A ClientError with no GraphQL errors (a proxy's 502 page), or a 2xx
      // body that is not GraphQL (a captive portal). Never print the message:
      // a ClientError's embeds the request variables, which can hold a PAT
      // (auth login) or other secrets, and the other's embeds the raw body.
      console.error(chalk.red(`Error: ${describeRequestFailure(error)}`));
    } else {
      // The CLI's own message (or a network error's): it can still embed server
      // text, such as project names, so print it stripped and on one line.
      console.error(chalk.red(`Error: ${sanitizeServerText(messageWithNetworkDetail(error), LOCAL_TEXT_MAX)}`));
    }
  } else {
    console.error(chalk.red("An unexpected error occurred"));
  }

  process.exit(1);
}
