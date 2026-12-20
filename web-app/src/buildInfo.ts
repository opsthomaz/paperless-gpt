// How the build that is running describes itself (GET /api/version).

export interface VersionInfo {
  version: string;
  commit: string;
  buildDate: string;
}

// Values of a build that was not stamped: the placeholders in version.go and
// the defaults of the container build.
const PLACEHOLDERS = new Set(["", "unknown", "devversion", "devcommit", "devbuilddate"]);

const known = (value: string | undefined | null): string | null => {
  const trimmed = (value ?? "").trim();
  return PLACEHOLDERS.has(trimmed.toLowerCase()) ? null : trimmed;
};

/** A commit id short enough to read, long enough to look up. */
const shortCommit = (commit: string): string =>
  /^[0-9a-f]{13,}$/i.test(commit) ? commit.slice(0, 12) : commit;

/**
 * The parts to show: version, commit and build date, each only when the
 * build knows it. An unstamped build says so instead of showing
 * placeholders that look like values.
 */
export const describeBuild = (
  info: VersionInfo
): { version: string; details: string[] } => {
  const version = known(info.version);
  const commit = known(info.commit);
  const buildDate = known(info.buildDate);

  const details: string[] = [];
  if (commit) details.push(`commit ${shortCommit(commit)}`);
  if (buildDate) details.push(`built ${buildDate}`);
  if (!commit && !buildDate) details.push("build not stamped with commit or date");

  return { version: version ?? "development build", details };
};
