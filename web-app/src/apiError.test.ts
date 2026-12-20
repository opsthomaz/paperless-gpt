import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { apiErrorMessage, apiErrorStatus, fetchErrorMessage } from "./apiError.ts";

describe("apiErrorMessage", () => {
  it("shows the backend's own explanation", () => {
    const err = {
      message: "Request failed with status code 403",
      response: {
        status: 403,
        data: { error: "Cross-site request refused: Origin does not match host" },
      },
    };
    assert.equal(
      apiErrorMessage(err, "Could not save."),
      "Cross-site request refused: Origin does not match host"
    );
  });

  it("falls back to the status when the answer explains nothing", () => {
    for (const data of [undefined, null, "", "<html>Bad gateway</html>", {}, { error: "" }, { error: 5 }]) {
      assert.equal(
        apiErrorMessage({ response: { status: 502, data } }, "Could not save."),
        "Could not save. (HTTP 502)"
      );
    }
  });

  it("says so when the backend did not answer", () => {
    const message = apiErrorMessage({ code: "ERR_NETWORK", message: "Network Error" }, "Could not load.");
    assert.match(message, /^Could not load\. /);
    assert.match(message, /did not answer/);
  });

  it("uses the fallback for anything else", () => {
    assert.equal(apiErrorMessage(new Error("boom"), "Could not load."), "Could not load.");
    assert.equal(apiErrorMessage(undefined, "Could not load."), "Could not load.");
    assert.equal(apiErrorMessage("text", "Could not load."), "Could not load.");
  });
});

describe("apiErrorStatus", () => {
  it("returns the status, or null without an answer", () => {
    assert.equal(apiErrorStatus({ response: { status: 404 } }), 404);
    assert.equal(apiErrorStatus({ code: "ERR_NETWORK" }), null);
    assert.equal(apiErrorStatus(null), null);
  });
});

describe("fetchErrorMessage", () => {
  it("reads the backend's error text", async () => {
    const res = { status: 400, json: async () => ({ error: "Invalid template" }) };
    assert.equal(await fetchErrorMessage(res, "Could not save the prompt."), "Invalid template");
  });

  it("survives an answer that is not JSON", async () => {
    const res = {
      status: 502,
      json: async () => {
        throw new SyntaxError("Unexpected token <");
      },
    };
    assert.equal(
      await fetchErrorMessage(res, "Could not save the prompt."),
      "Could not save the prompt. (HTTP 502)"
    );
  });
});
