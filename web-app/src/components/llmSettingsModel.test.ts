import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  canTestConnection,
  hasUnsavedChanges,
  isCatalogModel,
  modeLabel,
  requestErrorMessage,
  withModel,
  type CatalogEntry,
  type LLMSettingsData,
} from "./llmSettingsModel.ts";

const saved: LLMSettingsData = {
  mode: "api",
  api: { text_model: "claude-opus-5-5", vision_model: "claude-opus-5-5" },
  personal: { text_model: "sonnet", vision_model: "haiku" },
};

const catalog: CatalogEntry[] = [
  { id: "claude-opus-5-5", label: "Claude Opus 5.5", hint: "" },
  { id: "claude-haiku-5-5", label: "Claude Haiku 5.5", hint: "" },
];

describe("modeLabel", () => {
  it("names the two modes", () => {
    assert.equal(modeLabel("api"), "API credits");
    assert.equal(modeLabel("personal"), "Personal account");
  });

  it("passes an unknown mode through", () => {
    assert.equal(modeLabel("batch"), "batch");
  });
});

describe("isCatalogModel", () => {
  it("tells catalog entries from custom model ids", () => {
    assert.equal(isCatalogModel(catalog, "claude-haiku-5-5"), true);
    assert.equal(isCatalogModel(catalog, "my-own-model"), false);
    assert.equal(isCatalogModel([], "claude-opus-5-5"), false);
  });
});

describe("hasUnsavedChanges", () => {
  it("is false for an untouched draft", () => {
    assert.equal(hasUnsavedChanges(structuredClone(saved), saved), false);
  });

  it("sees a mode switch", () => {
    assert.equal(hasUnsavedChanges({ ...saved, mode: "personal" }, saved), true);
  });

  it("sees a model change in the mode that is not selected", () => {
    const draft = withModel(saved, "personal", "vision_model", "opus");
    assert.equal(hasUnsavedChanges(draft, saved), true);
  });
});

describe("withModel", () => {
  it("replaces one model and keeps everything else", () => {
    const draft = withModel(saved, "api", "text_model", "claude-haiku-5-5");
    assert.deepEqual(draft, {
      mode: "api",
      api: { text_model: "claude-haiku-5-5", vision_model: "claude-opus-5-5" },
      personal: { text_model: "sonnet", vision_model: "haiku" },
    });
    assert.equal(saved.api.text_model, "claude-opus-5-5", "the input is not mutated");
  });
});

describe("canTestConnection", () => {
  it("needs a classification model in the selected mode", () => {
    assert.equal(canTestConnection(saved), true);
    assert.equal(canTestConnection(withModel(saved, "api", "text_model", "  ")), false);
    // An empty model in the other mode does not matter.
    assert.equal(canTestConnection(withModel(saved, "personal", "text_model", "")), true);
  });
});

describe("requestErrorMessage", () => {
  it("prefers the server's error text", () => {
    const err = {
      message: "Request failed with status code 400",
      response: { data: { error: "api mode: classification model is required" } },
    };
    assert.equal(
      requestErrorMessage(err, "fallback"),
      "api mode: classification model is required"
    );
  });

  it("falls back to the server message, the error message, then the fallback", () => {
    assert.equal(
      requestErrorMessage({ response: { data: { message: "from server" } } }, "fallback"),
      "from server"
    );
    assert.equal(requestErrorMessage(new Error("Network Error"), "fallback"), "Network Error");
    assert.equal(requestErrorMessage({ response: { data: "<html>" } }, "fallback"), "fallback");
    assert.equal(requestErrorMessage(undefined, "fallback"), "fallback");
  });
});
