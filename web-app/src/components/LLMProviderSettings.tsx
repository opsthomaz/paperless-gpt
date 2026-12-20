/**
 * AI provider settings panel.
 *
 * Lets the user switch paperless-gpt between two ways of reaching Claude —
 * "API credits" (the provider configured in the environment, normally a
 * pay-per-token Anthropic API key) and "Personal account" (the user's Claude
 * subscription through the Claude Code CLI) — and pick the classification and
 * OCR/vision model for each mode. Changes are applied live by the backend
 * (PUT /api/llm-settings) without a container restart.
 */
import {
  CheckCircleIcon,
  ExclamationTriangleIcon,
} from "@heroicons/react/24/outline";
import axios from "axios";
import classNames from "classnames";
import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import Button from "./ui/Button";
import {
  EMPTY_SETTINGS,
  MODE_LABELS,
  canTestConnection,
  hasUnsavedChanges,
  isCatalogModel,
  modeLabel,
  requestErrorMessage,
  withModel,
  type CatalogEntry,
  type LLMMode,
  type LLMSettingsData,
  type LLMSettingsResponse,
  type ModeModels,
  type TestResult,
} from "./llmSettingsModel";

const CUSTOM_OPTION = "__custom__";

const inputClass =
  "w-full rounded-md border border-line bg-surface px-3 py-1.5 text-sm focus:border-primary focus:outline-hidden";

// ---------------------------------------------------------------------------
// Small presentational helpers
// ---------------------------------------------------------------------------

type DotColor = "pos" | "neg" | "warn";

const DOT_CLASSES: Record<DotColor, string> = {
  pos: "bg-pos",
  neg: "bg-neg",
  warn: "bg-warn",
};

/** One status bullet: a colored dot followed by its text. */
const StatusLine: React.FC<{ color: DotColor; children: React.ReactNode }> = ({
  color,
  children,
}) => (
  <p className="flex items-center gap-2 text-sm">
    <span
      aria-hidden="true"
      className={classNames(
        "inline-block h-2.5 w-2.5 shrink-0 rounded-full",
        DOT_CLASSES[color]
      )}
    />
    <span className="min-w-0">{children}</span>
  </p>
);

interface ModelSelectProps {
  id: string;
  label: string;
  value: string;
  catalog: CatalogEntry[];
  onChange: (value: string) => void;
}

/**
 * A <select> over the model catalog plus a trailing "Custom…" option that
 * reveals a free-text input. A value not present in the catalog is treated as
 * custom, so persisted custom ids round-trip without losing the text field.
 */
const ModelSelect: React.FC<ModelSelectProps> = ({
  id,
  label,
  value,
  catalog,
  onChange,
}) => {
  // The text field opens when the value is not a catalog entry, or once the user
  // explicitly picks "Custom…" (kept open even if they type a catalog id).
  const [explicitCustom, setExplicitCustom] = useState(false);
  const customOpen = explicitCustom || !isCatalogModel(catalog, value);
  const selected = catalog.find((entry) => entry.id === value);

  const handleSelect = (event: React.ChangeEvent<HTMLSelectElement>) => {
    if (event.target.value === CUSTOM_OPTION) {
      setExplicitCustom(true);
      return;
    }
    setExplicitCustom(false);
    onChange(event.target.value);
  };

  return (
    <div className="min-w-[220px] flex-1">
      <label htmlFor={id} className="block text-sm font-medium">
        {label}
      </label>
      <select
        id={id}
        value={customOpen ? CUSTOM_OPTION : value}
        onChange={handleSelect}
        className={classNames(inputClass, "mt-1")}
      >
        {catalog.map((entry) => (
          <option key={entry.id} value={entry.id}>
            {entry.label}
          </option>
        ))}
        <option value={CUSTOM_OPTION}>Custom…</option>
      </select>
      {customOpen && (
        <input
          type="text"
          aria-label={`${label} (custom model id)`}
          value={value}
          placeholder="model id, e.g. claude-sonnet-5-5"
          onChange={(event) => onChange(event.target.value)}
          className={classNames(inputClass, "mt-2 font-mono")}
        />
      )}
      <p className="mt-1 text-xs text-faint">
        {customOpen
          ? "Free-form model id; it is passed to the provider as-is."
          : selected?.hint}
      </p>
    </div>
  );
};

interface ModeCardProps {
  mode: LLMMode;
  selected: boolean;
  description: string;
  onSelect: (mode: LLMMode) => void;
  children: React.ReactNode;
}

/** One of the two mode choices: a radio button drawn as a card. */
const ModeCard: React.FC<ModeCardProps> = ({
  mode,
  selected,
  description,
  onSelect,
  children,
}) => (
  <label
    className={classNames(
      "min-w-[260px] flex-1 cursor-pointer rounded-lg border p-4 transition-colors duration-150 ease-out-quart",
      "focus-within:outline-solid focus-within:outline-2 focus-within:outline-offset-2 focus-within:outline-primary",
      selected
        ? "border-primary bg-primary-tint"
        : "border-line hover:border-faint"
    )}
  >
    <span className="flex items-center gap-2">
      <input
        type="radio"
        name="llm-mode"
        value={mode}
        checked={selected}
        onChange={() => onSelect(mode)}
        className="h-4 w-4 shrink-0 cursor-pointer accent-primary"
      />
      <span className="text-base font-semibold">{MODE_LABELS[mode]}</span>
    </span>
    <span className="mt-1 block text-xs text-muted">{description}</span>
    <span className="mt-3 block space-y-1">{children}</span>
  </label>
);

// ---------------------------------------------------------------------------
// Main component
// ---------------------------------------------------------------------------

/**
 * Loads the current selection and readiness from the backend, keeps an
 * editable draft, and offers "Test connection" (no side effects) and
 * "Save & apply" (hot-swaps the running providers).
 */
export default function LLMProviderSettings() {
  const [data, setData] = useState<LLMSettingsResponse | null>(null);
  const [draft, setDraft] = useState<LLMSettingsData>(EMPTY_SETTINGS);
  const [initial, setInitial] = useState<LLMSettingsData>(EMPTY_SETTINGS);

  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");

  const [saving, setSaving] = useState(false);
  const [saveMessage, setSaveMessage] = useState("");
  const [saveError, setSaveError] = useState("");

  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<TestResult | null>(null);

  const successTimer = useRef<number | null>(null);

  /** Loads settings, active providers, catalog and status; resets the draft to the saved state. */
  const fetchSettings = useCallback(async () => {
    try {
      const response = await axios.get<LLMSettingsResponse>("./api/llm-settings");
      setData(response.data);
      setDraft(response.data.settings);
      setInitial(response.data.settings);
      setLoadError("");
    } catch (err) {
      console.error("Error fetching AI provider settings:", err);
      setLoadError(requestErrorMessage(err, "Could not load AI provider settings."));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    fetchSettings();
    return () => {
      if (successTimer.current !== null) window.clearTimeout(successTimer.current);
    };
  }, [fetchSettings]);

  const dirty = useMemo(() => hasUnsavedChanges(draft, initial), [draft, initial]);

  /** Selects a mode in the draft; the other mode's models are kept for switching back. */
  const setMode = (mode: LLMMode) => {
    setDraft((prev) => ({ ...prev, mode }));
    setTestResult(null);
  };

  /** Updates one model field (text or vision) of one mode in the draft. */
  const setModel = (mode: LLMMode, field: keyof ModeModels, value: string) => {
    setDraft((prev) => withModel(prev, mode, field, value));
    setTestResult(null);
  };

  /** Sends one tiny prompt through the draft mode + classification model; never changes the running config. */
  const handleTest = async () => {
    setTesting(true);
    setTestResult(null);
    try {
      const response = await axios.post<TestResult>("./api/llm-settings/test", {
        mode: draft.mode,
        model: draft[draft.mode].text_model,
      });
      setTestResult(response.data);
    } catch (err) {
      console.error("Error testing the AI provider connection:", err);
      // A failed test answers with {ok: false, error}; show the server's message.
      setTestResult({
        ok: false,
        error: requestErrorMessage(err, "Connection test failed"),
      });
    } finally {
      setTesting(false);
    }
  };

  /** Applies the full draft on the backend, then reloads so "Active now" and the status reflect it. */
  const handleSave = async () => {
    setSaving(true);
    setSaveMessage("");
    setSaveError("");
    try {
      const response = await axios.put<{ message?: string }>(
        "./api/llm-settings",
        draft
      );
      setSaveMessage(response.data?.message || "AI provider settings applied.");
      await fetchSettings();
      if (successTimer.current !== null) window.clearTimeout(successTimer.current);
      successTimer.current = window.setTimeout(() => setSaveMessage(""), 4000);
    } catch (err) {
      console.error("Error saving AI provider settings:", err);
      setSaveError(
        requestErrorMessage(err, "Could not apply AI provider settings.")
      );
    } finally {
      setSaving(false);
    }
  };

  // -------------------------------------------------------------------------
  // Render
  // -------------------------------------------------------------------------

  const heading = (
    <div>
      <h2 id="llm-provider-heading" className="text-lg font-semibold">
        AI provider
      </h2>
      <p className="mt-1 max-w-prose text-sm text-muted">
        Choose how paperless-gpt talks to Claude. <strong>API credits</strong>{" "}
        uses the provider configured in the environment, normally a
        pay-per-token Anthropic API key. <strong>Personal account</strong> uses
        your Claude subscription through the Claude Code CLI: it draws on the
        subscription&apos;s usage limits, carries roughly 5x overhead per call,
        and is slower.
      </p>
    </div>
  );

  if (loading || !data) {
    return (
      <section
        aria-labelledby="llm-provider-heading"
        className="rounded-lg border border-line bg-surface p-6"
      >
        {heading}
        {loading ? (
          <div className="mt-5 space-y-2" aria-busy="true">
            <div className="h-5 w-64 animate-pulse rounded-sm bg-surface-2" />
            <div className="h-4 w-full max-w-xl animate-pulse rounded-sm bg-surface-2" />
            <span className="sr-only">Loading AI provider settings…</span>
          </div>
        ) : (
          <p role="alert" className="mt-4 text-sm text-neg">
            {loadError || "Could not load AI provider settings."}
          </p>
        )}
      </section>
    );
  }

  const { active, status } = data;
  const apiStatus = status.api;
  const personalStatus = status.personal;
  const selectedMode = draft.mode;
  const draftModels = draft[selectedMode];
  const catalog = data.catalog?.[selectedMode] ?? [];
  const canTest = !testing && !saving && canTestConnection(draft);
  const showLoginWarning = selectedMode === "personal" && !personalStatus.logged_in;

  return (
    <section
      aria-labelledby="llm-provider-heading"
      className="rounded-lg border border-line bg-surface p-6"
    >
      {heading}

      {active.error && (
        <p role="alert" className="mt-4 wrap-break-word text-sm text-neg">
          <span className="font-semibold">
            {modeLabel(active.mode)} is selected but not running.
          </span>{" "}
          No AI requests are made, and the service does not switch to another
          mode on its own. Reason: {active.error}
        </p>
      )}

      <p className="mt-4 border-l-2 border-primary bg-primary-tint px-3 py-2 text-sm">
        <span className="font-semibold">
          {active.error ? "Selected:" : "Active now:"}
        </span>{" "}
        {modeLabel(active.mode)} · classification{" "}
        <span className="break-all font-mono">
          {active.text_provider}/{active.text_model}
        </span>{" "}
        ·{" "}
        {active.ocr_enabled ? (
          <>
            OCR{" "}
            <span className="break-all font-mono">
              {active.vision_provider}/{active.vision_model}
            </span>
          </>
        ) : (
          "OCR disabled"
        )}
      </p>

      <div
        role="radiogroup"
        aria-label="AI provider mode"
        className="mt-5 flex flex-wrap gap-4"
      >
        <ModeCard
          mode="api"
          selected={selectedMode === "api"}
          description="Provider from the environment, billed per token."
          onSelect={setMode}
        >
          <StatusLine color={apiStatus.configured ? "pos" : "neg"}>
            {apiStatus.configured ? "API key configured" : "API key missing"}
            {apiStatus.provider && (
              <>
                {" "}
                · provider <span className="font-mono">{apiStatus.provider}</span>
              </>
            )}
          </StatusLine>
          {apiStatus.detail && (
            <span className="block text-xs text-faint">{apiStatus.detail}</span>
          )}
        </ModeCard>

        <ModeCard
          mode="personal"
          selected={selectedMode === "personal"}
          description="Your Claude subscription via the Claude Code CLI."
          onSelect={setMode}
        >
          <StatusLine color={personalStatus.cli_found ? "pos" : "neg"}>
            {personalStatus.cli_found ? (
              <>
                CLI found
                {personalStatus.cli_version && (
                  <>
                    {" "}
                    · <span className="font-mono">{personalStatus.cli_version}</span>
                  </>
                )}
              </>
            ) : (
              "Claude CLI not found in the container"
            )}
          </StatusLine>
          <StatusLine
            color={
              personalStatus.logged_in
                ? "pos"
                : personalStatus.cli_found
                  ? "warn"
                  : "neg"
            }
          >
            {personalStatus.logged_in ? (
              <>
                Logged in
                {personalStatus.email ? ` as ${personalStatus.email}` : ""}
                {personalStatus.auth_method ? ` (${personalStatus.auth_method})` : ""}
              </>
            ) : (
              "Not logged in"
            )}
          </StatusLine>
          {personalStatus.detail && (
            <span className="block text-xs text-faint">{personalStatus.detail}</span>
          )}
        </ModeCard>
      </div>

      <h3 className="mt-6 text-sm font-semibold">
        Models for {MODE_LABELS[selectedMode]}
      </h3>
      <div className="mt-2 flex flex-wrap gap-4">
        <ModelSelect
          key={`${selectedMode}-text`}
          id={`llm-${selectedMode}-text-model`}
          label="Classification model"
          value={draftModels.text_model}
          catalog={catalog}
          onChange={(value) => setModel(selectedMode, "text_model", value)}
        />
        <ModelSelect
          key={`${selectedMode}-vision`}
          id={`llm-${selectedMode}-vision-model`}
          label="OCR / vision model"
          value={draftModels.vision_model}
          catalog={catalog}
          onChange={(value) => setModel(selectedMode, "vision_model", value)}
        />
      </div>

      {showLoginWarning && (
        <div
          role="alert"
          className="mt-4 flex items-start gap-2 border-l-2 border-warn bg-warn-tint px-3 py-2 text-xs text-warn"
        >
          <ExclamationTriangleIcon
            className="mt-0.5 h-4 w-4 shrink-0"
            aria-hidden="true"
          />
          <p>
            <span className="font-semibold">
              The container&apos;s Claude CLI is not logged in.
            </span>{" "}
            On the server run <code className="font-mono">claude setup-token</code>,
            set the token as{" "}
            <code className="font-mono">CLAUDE_CODE_OAUTH_TOKEN</code> in the
            environment of the paperless-gpt container, then recreate the
            container.
          </p>
        </div>
      )}

      {testResult && (
        <p
          role="status"
          className={classNames(
            "mt-4 wrap-break-word text-sm",
            testResult.ok ? "text-pos" : "text-neg"
          )}
        >
          {testResult.ok ? (
            <>
              OK
              {typeof testResult.latency_ms === "number" && (
                <> · {Math.round(testResult.latency_ms)} ms</>
              )}
              {testResult.reply && (
                <>
                  {" "}
                  · reply: <span className="font-mono">{testResult.reply}</span>
                </>
              )}
            </>
          ) : (
            <>Test failed: {testResult.error || "unknown error"}</>
          )}
        </p>
      )}

      <div className="mt-5 flex flex-wrap items-center justify-between gap-3 border-t border-line pt-4">
        <div className="min-h-5 min-w-0 text-sm" aria-live="polite">
          {saveMessage && (
            <p role="status" className="inline-flex items-center gap-1.5 text-pos">
              <CheckCircleIcon className="h-4 w-4 shrink-0" aria-hidden="true" />
              {saveMessage}
            </p>
          )}
          {saveError && (
            <p role="alert" className="wrap-break-word text-neg">
              {saveError}
            </p>
          )}
        </div>
        <div className="flex items-center gap-3">
          <Button
            type="button"
            variant="secondary"
            onClick={handleTest}
            disabled={!canTest}
            loading={testing}
          >
            {testing ? "Testing" : "Test connection"}
          </Button>
          <Button
            type="button"
            variant="primary"
            onClick={handleSave}
            disabled={!dirty}
            loading={saving}
          >
            {saving ? "Applying" : "Save & apply"}
          </Button>
        </div>
      </div>
    </section>
  );
}
