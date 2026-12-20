// Types and pure helpers for the AI provider settings panel. They mirror the
// backend contract of GET/PUT /api/llm-settings and POST /api/llm-settings/test.

export type LLMMode = "api" | "personal";

export interface ModeModels {
  text_model: string;
  vision_model: string;
}

export interface LLMSettingsData {
  mode: LLMMode;
  api: ModeModels;
  personal: ModeModels;
}

export interface ActiveInfo {
  mode: string;
  text_provider: string;
  text_model: string;
  vision_provider: string;
  vision_model: string;
  ocr_enabled: boolean;
  /** Why the selected mode is not running; unset while it runs. */
  error?: string;
}

export interface CatalogEntry {
  id: string;
  label: string;
  hint: string;
}

export interface Catalog {
  api: CatalogEntry[];
  personal: CatalogEntry[];
}

export interface ApiStatus {
  provider: string;
  configured: boolean;
  detail: string;
}

export interface PersonalStatus {
  cli_found: boolean;
  cli_version: string;
  logged_in: boolean;
  auth_method: string;
  email: string;
  detail: string;
}

export interface LLMSettingsResponse {
  settings: LLMSettingsData;
  active: ActiveInfo;
  catalog: Catalog;
  status: {
    api: ApiStatus;
    personal: PersonalStatus;
  };
}

export interface TestResult {
  ok: boolean;
  latency_ms?: number;
  reply?: string;
  error?: string;
}

export const MODE_LABELS: Record<LLMMode, string> = {
  api: "API credits",
  personal: "Personal account",
};

export const EMPTY_SETTINGS: LLMSettingsData = {
  mode: "api",
  api: { text_model: "", vision_model: "" },
  personal: { text_model: "", vision_model: "" },
};

/** The label of a mode, or the raw value for one this UI does not know. */
export function modeLabel(mode: string): string {
  return mode === "api" || mode === "personal" ? MODE_LABELS[mode] : mode;
}

/** Whether a model id is one of the catalog entries (otherwise it is a custom id). */
export function isCatalogModel(catalog: CatalogEntry[], modelId: string): boolean {
  return catalog.some((entry) => entry.id === modelId);
}

/** Whether the draft differs from the saved selection. */
export function hasUnsavedChanges(
  draft: LLMSettingsData,
  saved: LLMSettingsData
): boolean {
  const modes: LLMMode[] = ["api", "personal"];
  return (
    draft.mode !== saved.mode ||
    modes.some(
      (mode) =>
        draft[mode].text_model !== saved[mode].text_model ||
        draft[mode].vision_model !== saved[mode].vision_model
    )
  );
}

/** The draft with one model of one mode replaced; the other mode is kept as is. */
export function withModel(
  draft: LLMSettingsData,
  mode: LLMMode,
  field: keyof ModeModels,
  value: string
): LLMSettingsData {
  return { ...draft, [mode]: { ...draft[mode], [field]: value } };
}

/** Whether the selected mode has a classification model to test with. */
export function canTestConnection(draft: LLMSettingsData): boolean {
  return draft[draft.mode].text_model.trim() !== "";
}

/**
 * The message of a failed request: the server's own error text when the
 * response carries one, otherwise the error's message, otherwise `fallback`.
 */
export function requestErrorMessage(err: unknown, fallback: string): string {
  if (typeof err === "object" && err !== null) {
    const response = (err as { response?: { data?: unknown } }).response;
    const data = response?.data;
    if (typeof data === "object" && data !== null) {
      const { error, message } = data as { error?: unknown; message?: unknown };
      if (typeof error === "string" && error) return error;
      if (typeof message === "string" && message) return message;
    }
    const message = (err as { message?: unknown }).message;
    if (typeof message === "string" && message) return message;
  }
  return fallback;
}
