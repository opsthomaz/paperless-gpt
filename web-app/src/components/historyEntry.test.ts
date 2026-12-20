import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  truncationNote,
  undoButtonState,
  undoErrorMessage,
} from "./historyEntry.ts";

describe("undoButtonState", () => {
  it("offers undo for an entry that can be undone", () => {
    assert.deepEqual(undoButtonState({ Undone: false, Undoable: true }), {
      disabled: false,
      reason: "",
    });
  });

  it("offers undo when the server does not say", () => {
    assert.equal(undoButtonState({ Undone: false }).disabled, false);
  });

  it("disables the button with the reason when the entry cannot be undone", () => {
    assert.deepEqual(
      undoButtonState({
        Undone: false,
        Undoable: false,
        UndoBlockedReason: "the document type before this change was not recorded",
      }),
      {
        disabled: true,
        reason:
          "Cannot be undone: the document type before this change was not recorded.",
      }
    );
    assert.deepEqual(undoButtonState({ Undone: false, Undoable: false }), {
      disabled: true,
      reason: "Cannot be undone.",
    });
  });

  it("shows no reason for an entry that was already undone", () => {
    assert.deepEqual(
      undoButtonState({
        Undone: true,
        Undoable: false,
        UndoBlockedReason: "this entry has already been undone",
      }),
      { disabled: true, reason: "" }
    );
  });
});

describe("truncationNote", () => {
  it("is empty for a value shown in full", () => {
    assert.equal(truncationNote(120, 120, false), "");
    assert.equal(truncationNote(120, undefined, undefined), "");
  });

  it("says how much of a long value is shown", () => {
    assert.equal(
      truncationNote(2000, 134994, true),
      "Showing the first 2,000 of 134,994 characters."
    );
    assert.equal(
      truncationNote(2000, undefined, true),
      "Showing the first 2,000 characters."
    );
  });
});

describe("undoErrorMessage", () => {
  it("uses the server's message", () => {
    assert.equal(
      undoErrorMessage(409, {
        error: "not undone: the document's title changed again after this entry",
      }),
      "Not undone: the document's title changed again after this entry"
    );
  });

  it("falls back to the status", () => {
    assert.equal(undoErrorMessage(500, null), "Failed to undo modification (HTTP 500)");
    assert.equal(undoErrorMessage(502, { error: "  " }), "Failed to undo modification (HTTP 502)");
    assert.equal(undoErrorMessage(500, "text"), "Failed to undo modification (HTTP 500)");
  });
});
