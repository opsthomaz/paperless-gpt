// What to tell the user when a request to the backend failed.
//
// The backend answers errors with {"error": "..."} and the text is written
// for the user: why a provider refused, what a setting must look like, that a
// request was refused as cross-site. Showing "Request failed with status code
// 500" instead throws that away.

interface ErrorLike {
  message?: unknown;
  code?: unknown;
  response?: {
    status?: unknown;
    data?: unknown;
  };
}

const serverErrorText = (data: unknown): string | null => {
  if (data && typeof data === "object" && "error" in data) {
    const text = (data as { error?: unknown }).error;
    if (typeof text === "string" && text.trim() !== "") return text.trim();
  }
  return null;
};

/** The HTTP status of a failed request, or null when no answer arrived. */
export const apiErrorStatus = (err: unknown): number | null => {
  const status = (err as ErrorLike | null)?.response?.status;
  return typeof status === "number" ? status : null;
};

/**
 * A message for a failed request: the backend's own explanation when it gave
 * one, otherwise `fallback` with what is known (no connection, HTTP status).
 * Works for axios errors, for `Error`s thrown after a failed `fetch`, and
 * for anything else that was thrown.
 */
export const apiErrorMessage = (err: unknown, fallback: string): string => {
  const e = (err ?? {}) as ErrorLike;
  const fromServer = serverErrorText(e.response?.data);
  if (fromServer) return fromServer;

  const status = apiErrorStatus(err);
  if (status !== null) return `${fallback} (HTTP ${status})`;

  // axios reports a request that got no answer at all with these codes.
  if (e.code === "ERR_NETWORK" || e.code === "ECONNABORTED" || e.code === "ETIMEDOUT") {
    return `${fallback} The paperless-gpt backend did not answer; check that it is running and reachable.`;
  }
  return fallback;
};

/**
 * Reads the error of a failed `fetch` response: the backend's {"error"} text
 * when there is one, otherwise `fallback` with the status.
 */
export const fetchErrorMessage = async (
  res: { status: number; json: () => Promise<unknown> },
  fallback: string
): Promise<string> => {
  try {
    const fromServer = serverErrorText(await res.json());
    if (fromServer) return fromServer;
  } catch {
    // Not JSON (a proxy's error page, an empty body).
  }
  return `${fallback} (HTTP ${res.status})`;
};
