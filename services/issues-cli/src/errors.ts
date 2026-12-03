import chalk from "chalk";
// client.js must not import this module: that would be an import cycle.
import { isAuthError, is429Error, RefreshFailedError } from "./client.js";
import { messageWithNetworkDetail } from "./network.js";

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
      console.error(chalk.yellow(`Refresh token rejected: ${rejection}`));
    }
    console.error(chalk.yellow("Your session has expired. Please re-authenticate:"));
    console.error(chalk.yellow("  issues auth login"));
  } else if (error instanceof Error) {
    const gqlError = error as { response?: { errors?: Array<{ message: string }> } };
    if (gqlError.response?.errors) {
      for (const err of gqlError.response.errors) {
        console.error(chalk.red(`Error: ${err.message}`));
      }
    } else {
      console.error(chalk.red(`Error: ${messageWithNetworkDetail(error)}`));
    }
  } else {
    console.error(chalk.red("An unexpected error occurred"));
  }

  process.exit(1);
}
