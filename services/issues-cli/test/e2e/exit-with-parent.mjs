// Preloaded (node --import) into the e2e test server by helpers.ts. The test worker
// holds the other end of this process's stdin pipe. When the worker goes away, for
// any reason including SIGKILL, the pipe closes and the server exits with it, so an
// aborted test run can't leave servers behind.
const exit = () => process.exit(0);
process.stdin.on("end", exit);
process.stdin.on("close", exit);
process.stdin.on("error", exit);
process.stdin.resume();
