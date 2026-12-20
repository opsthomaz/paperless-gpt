import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { describeBuild } from "./buildInfo.ts";

describe("describeBuild", () => {
  it("shows version, commit and build date of a stamped build", () => {
    assert.deepEqual(
      describeBuild({
        version: "v1.4.0-12-gb997c4d",
        commit: "b997c4d0a1b2c3d4e5f60718293a4b5c6d7e8f90",
        buildDate: "2026-12-20T10:00:00Z",
      }),
      {
        version: "v1.4.0-12-gb997c4d",
        details: ["commit b997c4d0a1b2", "built 2026-12-20T10:00:00Z"],
      }
    );
  });

  it("keeps a commit that is already short, or marked as modified", () => {
    assert.deepEqual(
      describeBuild({ version: "docker-local", commit: "b997c4d", buildDate: "unknown" }).details,
      ["commit b997c4d"]
    );
    assert.deepEqual(
      describeBuild({ version: "x", commit: "b997c4d0a1b2-modified", buildDate: "" }).details,
      ["commit b997c4d0a1b2-modified"]
    );
  });

  it("does not show placeholders as if they were values", () => {
    assert.deepEqual(
      describeBuild({ version: "docker-dev", commit: "unknown", buildDate: "unknown" }),
      { version: "docker-dev", details: ["build not stamped with commit or date"] }
    );
    assert.deepEqual(
      describeBuild({ version: "devVersion", commit: "devCommit", buildDate: "devBuildDate" }),
      { version: "development build", details: ["build not stamped with commit or date"] }
    );
  });
});
