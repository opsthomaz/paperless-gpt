// What the History page knows about one entry of GET /api/modifications.
export interface HistoryEntry {
  ID: number;
  DocumentID: number;
  DateChanged: string;
  ModField: string;
  PreviousValue: string;
  NewValue: string;
  Undone: boolean;
  UndoneDate: string | null;
  // The list carries only the start of long values (document text).
  PreviousLength?: number;
  NewLength?: number;
  PreviousTruncated?: boolean;
  NewTruncated?: boolean;
  // Whether the previous value can be restored, and why not when it cannot.
  // Absent on a server that does not report it: the entry is then offered.
  Undoable?: boolean;
  UndoBlockedReason?: string;
}

export interface UndoButtonState {
  disabled: boolean;
  /** Shown next to the button when the entry cannot be undone. */
  reason: string;
}

const capitalize = (text: string): string =>
  text ? text.charAt(0).toUpperCase() + text.slice(1) : text;

/** Whether the undo button of an entry is offered, and why not. */
export const undoButtonState = (
  entry: Pick<HistoryEntry, "Undone" | "Undoable" | "UndoBlockedReason">
): UndoButtonState => {
  if (entry.Undone) {
    return { disabled: true, reason: "" };
  }
  if (entry.Undoable === false) {
    const reason = (entry.UndoBlockedReason || "").trim();
    return {
      disabled: true,
      reason: reason ? `Cannot be undone: ${reason}.` : "Cannot be undone.",
    };
  }
  return { disabled: false, reason: "" };
};

/** A note for a value the list shows only the start of. */
export const truncationNote = (
  shownLength: number,
  fullLength: number | undefined,
  truncated: boolean | undefined
): string => {
  if (!truncated) {
    return "";
  }
  const total =
    typeof fullLength === "number" && fullLength > shownLength
      ? ` of ${fullLength.toLocaleString("en-US")}`
      : "";
  return `Showing the first ${shownLength.toLocaleString("en-US")}${total} characters.`;
};

/** The message to show when the server refused or failed an undo. */
export const undoErrorMessage = (status: number, body: unknown): string => {
  if (body && typeof body === "object") {
    const message = (body as { error?: unknown }).error;
    if (typeof message === "string" && message.trim() !== "") {
      return capitalize(message.trim());
    }
  }
  return `Failed to undo modification (HTTP ${status})`;
};
