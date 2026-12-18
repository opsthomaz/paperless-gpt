/**
 * AI Provider settings panel.
 *
 * Lets the user switch paperless-gpt between two ways of reaching Claude —
 * "API credits" (pay-per-token Anthropic API key) and "Personal account" (the
 * user's Claude subscription through the Claude Code CLI) — and pick the
 * classification and OCR/vision model for each mode. Changes are applied live
 * by the backend (PUT /api/llm-settings) without a container restart.
 */
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import axios from 'axios';

// ---------------------------------------------------------------------------
// Types mirroring the backend contract (GET/PUT /api/llm-settings, POST /api/llm-settings/test)
// ---------------------------------------------------------------------------

type LLMMode = 'api' | 'personal';

interface ModeModels {
  text_model: string;
  vision_model: string;
}

interface LLMSettingsData {
  mode: LLMMode;
  api: ModeModels;
  personal: ModeModels;
}

interface ActiveInfo {
  mode: string;
  text_provider: string;
  text_model: string;
  vision_provider: string;
  vision_model: string;
  ocr_enabled: boolean;
}

interface CatalogEntry {
  id: string;
  label: string;
  hint: string;
}

interface Catalog {
  api: CatalogEntry[];
  personal: CatalogEntry[];
}

interface ApiStatus {
  provider: string;
  configured: boolean;
  detail: string;
}

interface PersonalStatus {
  cli_found: boolean;
  cli_version: string;
  logged_in: boolean;
  auth_method: string;
  email: string;
  detail: string;
}

interface LLMSettingsResponse {
  settings: LLMSettingsData;
  active: ActiveInfo;
  catalog: Catalog;
  status: {
    api: ApiStatus;
    personal: PersonalStatus;
  };
}

interface TestResult {
  ok: boolean;
  latency_ms?: number;
  reply?: string;
  error?: string;
}

const MODE_LABELS: Record<LLMMode, string> = {
  api: 'API credits',
  personal: 'Personal account',
};

const CUSTOM_OPTION = '__custom__';

const EMPTY_SETTINGS: LLMSettingsData = {
  mode: 'api',
  api: { text_model: '', vision_model: '' },
  personal: { text_model: '', vision_model: '' },
};

/** Extracts a readable message from an axios/server error, falling back to `fallback`. */
function errorMessage(err: unknown, fallback: string): string {
  if (axios.isAxiosError(err)) {
    const data = err.response?.data as { error?: string; message?: string } | undefined;
    if (data?.error) return data.error;
    if (data?.message) return data.message;
    if (err.message) return err.message;
  }
  if (err instanceof Error && err.message) return err.message;
  return fallback;
}

// ---------------------------------------------------------------------------
// Small presentational helpers
// ---------------------------------------------------------------------------

type DotColor = 'green' | 'red' | 'amber';

const DOT_CLASSES: Record<DotColor, string> = {
  green: 'bg-green-500',
  red: 'bg-red-500',
  amber: 'bg-amber-400',
};

/** One status bullet: a colored dot followed by its text. */
const StatusLine: React.FC<{ color: DotColor; children: React.ReactNode }> = ({ color, children }) => (
  <p className="flex items-center gap-2 text-sm text-gray-700 dark:text-gray-300">
    <span aria-hidden="true" className={`inline-block h-2.5 w-2.5 flex-shrink-0 rounded-full ${DOT_CLASSES[color]}`} />
    <span>{children}</span>
  </p>
);

/** Small inline spinner shown while a request is in flight. */
const Spinner: React.FC = () => (
  <span
    aria-hidden="true"
    className="inline-block h-4 w-4 animate-spin rounded-full border-2 border-current border-t-transparent align-[-2px]"
  />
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
const ModelSelect: React.FC<ModelSelectProps> = ({ id, label, value, catalog, onChange }) => {
  const inCatalog = catalog.some((c) => c.id === value);
  // The text field opens when the value is not a catalog entry, or once the user
  // explicitly picks "Custom…" (kept open even if they type a catalog id).
  const [explicitCustom, setExplicitCustom] = useState(false);
  const customOpen = explicitCustom || !inCatalog;

  const selectValue = customOpen ? CUSTOM_OPTION : value;
  const selected = catalog.find((c) => c.id === value);

  const handleSelect = (e: React.ChangeEvent<HTMLSelectElement>) => {
    const v = e.target.value;
    if (v === CUSTOM_OPTION) {
      setExplicitCustom(true);
      return;
    }
    setExplicitCustom(false);
    onChange(v);
  };

  return (
    <div className="flex-1 min-w-[220px]">
      <label htmlFor={id} className="block text-sm font-medium text-gray-800 dark:text-gray-200">
        {label}
      </label>
      <select
        id={id}
        value={selectValue}
        onChange={handleSelect}
        className="mt-1 w-full rounded-md border border-gray-300 bg-white px-3 py-2 text-sm text-gray-900 focus:border-blue-500 focus:outline-none focus:ring-2 focus:ring-blue-500 dark:border-gray-600 dark:bg-gray-700 dark:text-gray-100"
      >
        {catalog.map((c) => (
          <option key={c.id} value={c.id}>
            {c.label}
          </option>
        ))}
        <option value={CUSTOM_OPTION}>Custom…</option>
      </select>
      {customOpen && (
        <input
          type="text"
          aria-label={`${label} (custom model id)`}
          value={value}
          placeholder="model id, e.g. claude-sonnet-5"
          onChange={(e) => onChange(e.target.value)}
          className="mt-2 w-full rounded-md border border-gray-300 bg-white px-3 py-2 font-mono text-sm text-gray-900 focus:border-blue-500 focus:outline-none focus:ring-2 focus:ring-blue-500 dark:border-gray-600 dark:bg-gray-700 dark:text-gray-100"
        />
      )}
      {!customOpen && selected?.hint && (
        <p className="mt-1 text-xs text-gray-500 dark:text-gray-400">{selected.hint}</p>
      )}
      {customOpen && (
        <p className="mt-1 text-xs text-gray-500 dark:text-gray-400">
          Free-form model id; it is passed to the provider as-is.
        </p>
      )}
    </div>
  );
};

// ---------------------------------------------------------------------------
// Main component
// ---------------------------------------------------------------------------

/**
 * Settings panel component: loads the current selection and readiness from the
 * backend, keeps an editable draft, and offers "Test connection" (no side
 * effects) and "Save & apply" (hot-swaps the running providers).
 */
export default function LLMProviderSettings() {
  const [data, setData] = useState<LLMSettingsResponse | null>(null);
  const [draft, setDraft] = useState<LLMSettingsData>(EMPTY_SETTINGS);
  const [initial, setInitial] = useState<LLMSettingsData>(EMPTY_SETTINGS);

  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');

  const [saving, setSaving] = useState(false);
  const [saveMessage, setSaveMessage] = useState('');
  const [saveError, setSaveError] = useState('');

  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<TestResult | null>(null);

  const successTimer = useRef<number | null>(null);

  /** Loads settings, active providers, catalog and status; resets the draft to the saved state. */
  const fetchSettings = useCallback(async () => {
    try {
      const response = await axios.get<LLMSettingsResponse>('./api/llm-settings');
      const payload = response.data;
      setData(payload);
      setDraft(payload.settings);
      setInitial(payload.settings);
      setLoadError('');
    } catch (err) {
      console.error('Error fetching LLM settings:', err);
      setLoadError(errorMessage(err, 'Failed to load AI provider settings'));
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

  const hasChanges = useMemo(() => JSON.stringify(draft) !== JSON.stringify(initial), [draft, initial]);

  /** Model catalog for a mode (empty when the backend sent none). */
  const catalogFor = (mode: LLMMode): CatalogEntry[] => data?.catalog?.[mode] ?? [];

  /** Selects a mode in the draft; the other mode's models are kept for switching back. */
  const setMode = (mode: LLMMode) => {
    setDraft((prev) => ({ ...prev, mode }));
    setTestResult(null);
  };

  /** Updates one model field (text or vision) of one mode in the draft. */
  const setModel = (mode: LLMMode, field: keyof ModeModels, value: string) => {
    setDraft((prev) => ({ ...prev, [mode]: { ...prev[mode], [field]: value } }));
    setTestResult(null);
  };

  /** Keyboard support for the mode cards: Enter/Space selects, arrow keys move between cards. */
  const handleCardKey = (mode: LLMMode) => (e: React.KeyboardEvent<HTMLDivElement>) => {
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault();
      setMode(mode);
    } else if (e.key === 'ArrowLeft' || e.key === 'ArrowRight' || e.key === 'ArrowUp' || e.key === 'ArrowDown') {
      e.preventDefault();
      const next: LLMMode = mode === 'api' ? 'personal' : 'api';
      setMode(next);
      const el = document.getElementById(`llm-mode-card-${next}`);
      el?.focus();
    }
  };

  /** Sends one tiny prompt through the draft mode + classification model; never changes the running config. */
  const handleTest = async () => {
    setTesting(true);
    setTestResult(null);
    try {
      const response = await axios.post<TestResult>('./api/llm-settings/test', {
        mode: draft.mode,
        model: draft[draft.mode].text_model,
      });
      setTestResult(response.data);
    } catch (err) {
      console.error('Error testing LLM connection:', err);
      // A 502 with {ok:false, error} lands here; surface the server's message.
      const serverBody = axios.isAxiosError(err) ? (err.response?.data as TestResult | undefined) : undefined;
      if (serverBody && typeof serverBody === 'object' && 'ok' in serverBody) {
        setTestResult({ ok: false, error: serverBody.error || errorMessage(err, 'Connection test failed') });
      } else {
        setTestResult({ ok: false, error: errorMessage(err, 'Connection test failed') });
      }
    } finally {
      setTesting(false);
    }
  };

  /** Applies the full draft on the backend, then reloads so "Active now" and the status reflect it. */
  const handleSave = async () => {
    setSaving(true);
    setSaveMessage('');
    setSaveError('');
    try {
      const response = await axios.put<{ message?: string }>('./api/llm-settings', draft);
      setSaveMessage(response.data?.message || 'AI provider settings applied');
      await fetchSettings();
      if (successTimer.current !== null) window.clearTimeout(successTimer.current);
      successTimer.current = window.setTimeout(() => setSaveMessage(''), 4000);
    } catch (err) {
      console.error('Error saving LLM settings:', err);
      setSaveError(errorMessage(err, 'Failed to apply AI provider settings'));
    } finally {
      setSaving(false);
    }
  };

  // -------------------------------------------------------------------------
  // Render
  // -------------------------------------------------------------------------

  if (loading) return <div className="text-gray-400">Loading AI provider settings...</div>;

  if (!data) {
    return (
      <div>
        <h1 className="mb-4 text-3xl font-bold text-gray-800 dark:text-gray-200">AI Provider</h1>
        <div className="rounded border border-red-400 bg-red-100 px-4 py-3 text-red-700" role="alert">
          {loadError || 'Failed to load AI provider settings'}
        </div>
      </div>
    );
  }

  const { active, status } = data;
  const activeModeLabel = MODE_LABELS[active.mode as LLMMode] ?? active.mode;
  const apiStatus = status.api;
  const personalStatus = status.personal;
  const selectedMode = draft.mode;
  const draftModels = draft[selectedMode];
  const canTest = !testing && !saving && draftModels.text_model.trim() !== '';
  const showLoginWarning = selectedMode === 'personal' && !personalStatus.logged_in;

  const cardBase =
    'flex-1 min-w-[260px] cursor-pointer rounded-lg border-2 p-4 transition-colors focus:outline-none focus:ring-2 focus:ring-blue-500 focus:ring-offset-2 dark:focus:ring-offset-gray-900';
  const cardSelected = 'border-blue-600 bg-blue-50 dark:border-blue-500 dark:bg-blue-900/30';
  const cardIdle = 'border-gray-300 bg-white hover:border-blue-400 dark:border-gray-600 dark:bg-gray-800 dark:hover:border-blue-400';

  return (
    <div>
      <div className="mb-6">
        <h1 className="text-3xl font-bold text-gray-800 dark:text-gray-200">AI Provider</h1>
        <p className="mt-2 text-sm text-gray-600 dark:text-gray-400">
          Choose how paperless-gpt talks to Claude. <strong>API credits</strong> uses a pay-per-token Anthropic
          API key. <strong>Personal account</strong> uses your Claude subscription through the Claude Code CLI:
          it draws on the subscription&apos;s usage limits, carries roughly 5x overhead per call, and is slower.
        </p>
      </div>

      <div className="mb-6 rounded-md border border-blue-200 bg-blue-50 px-4 py-2 text-sm text-blue-900 dark:border-blue-800 dark:bg-blue-900/30 dark:text-blue-200">
        <span className="font-semibold">Active now:</span> {activeModeLabel} · classification{' '}
        <span className="font-mono">
          {active.text_provider}/{active.text_model}
        </span>{' '}
        · {active.ocr_enabled ? (
          <>
            OCR{' '}
            <span className="font-mono">
              {active.vision_provider}/{active.vision_model}
            </span>
          </>
        ) : (
          'OCR disabled'
        )}
      </div>

      <div role="radiogroup" aria-label="AI provider mode" className="mb-6 flex flex-wrap gap-4">
        {/* API credits card */}
        <div
          id="llm-mode-card-api"
          role="radio"
          aria-checked={selectedMode === 'api'}
          tabIndex={selectedMode === 'api' ? 0 : -1}
          onClick={() => setMode('api')}
          onKeyDown={handleCardKey('api')}
          className={`${cardBase} ${selectedMode === 'api' ? cardSelected : cardIdle}`}
        >
          <div className="mb-2 flex items-center gap-2">
            <span
              aria-hidden="true"
              className={`inline-block h-4 w-4 rounded-full border-2 ${
                selectedMode === 'api' ? 'border-blue-600 bg-blue-600 dark:border-blue-400 dark:bg-blue-400' : 'border-gray-400'
              }`}
            />
            <h2 className="text-lg font-semibold text-gray-800 dark:text-gray-100">{MODE_LABELS.api}</h2>
          </div>
          <p className="mb-3 text-xs text-gray-600 dark:text-gray-400">Anthropic API key, billed per token.</p>
          <StatusLine color={apiStatus.configured ? 'green' : 'red'}>
            {apiStatus.configured ? 'API key configured' : 'API key missing'}
            {apiStatus.provider && (
              <>
                {' '}
                · provider <span className="font-mono">{apiStatus.provider}</span>
              </>
            )}
          </StatusLine>
          {apiStatus.detail && <p className="mt-1 text-xs text-gray-500 dark:text-gray-400">{apiStatus.detail}</p>}
        </div>

        {/* Personal account card */}
        <div
          id="llm-mode-card-personal"
          role="radio"
          aria-checked={selectedMode === 'personal'}
          tabIndex={selectedMode === 'personal' ? 0 : -1}
          onClick={() => setMode('personal')}
          onKeyDown={handleCardKey('personal')}
          className={`${cardBase} ${selectedMode === 'personal' ? cardSelected : cardIdle}`}
        >
          <div className="mb-2 flex items-center gap-2">
            <span
              aria-hidden="true"
              className={`inline-block h-4 w-4 rounded-full border-2 ${
                selectedMode === 'personal'
                  ? 'border-blue-600 bg-blue-600 dark:border-blue-400 dark:bg-blue-400'
                  : 'border-gray-400'
              }`}
            />
            <h2 className="text-lg font-semibold text-gray-800 dark:text-gray-100">{MODE_LABELS.personal}</h2>
          </div>
          <p className="mb-3 text-xs text-gray-600 dark:text-gray-400">
            Your Claude subscription via the Claude Code CLI.
          </p>
          <div className="space-y-1">
            <StatusLine color={personalStatus.cli_found ? 'green' : 'red'}>
              {personalStatus.cli_found ? (
                <>
                  CLI found
                  {personalStatus.cli_version && (
                    <>
                      {' '}
                      · <span className="font-mono">{personalStatus.cli_version}</span>
                    </>
                  )}
                </>
              ) : (
                'Claude CLI not found in the container'
              )}
            </StatusLine>
            <StatusLine color={personalStatus.logged_in ? 'green' : personalStatus.cli_found ? 'amber' : 'red'}>
              {personalStatus.logged_in ? (
                <>
                  Logged in{personalStatus.email ? ` as ${personalStatus.email}` : ''}
                  {personalStatus.auth_method ? ` (${personalStatus.auth_method})` : ''}
                </>
              ) : (
                'Not logged in'
              )}
            </StatusLine>
          </div>
          {personalStatus.detail && (
            <p className="mt-1 text-xs text-gray-500 dark:text-gray-400">{personalStatus.detail}</p>
          )}
        </div>
      </div>

      <div className="rounded-lg bg-white p-4 shadow dark:bg-gray-800">
        <h3 className="mb-3 text-base font-semibold text-gray-800 dark:text-gray-100">
          Models for {MODE_LABELS[selectedMode]}
        </h3>

        <div className="flex flex-wrap gap-4">
          <ModelSelect
            key={`${selectedMode}-text`}
            id={`llm-${selectedMode}-text-model`}
            label="Classification model"
            value={draftModels.text_model}
            catalog={catalogFor(selectedMode)}
            onChange={(v) => setModel(selectedMode, 'text_model', v)}
          />
          <ModelSelect
            key={`${selectedMode}-vision`}
            id={`llm-${selectedMode}-vision-model`}
            label="OCR / vision model"
            value={draftModels.vision_model}
            catalog={catalogFor(selectedMode)}
            onChange={(v) => setModel(selectedMode, 'vision_model', v)}
          />
        </div>

        {showLoginWarning && (
          <div className="mt-4 rounded border border-amber-400 bg-amber-50 px-4 py-3 text-sm text-amber-900 dark:border-amber-600 dark:bg-amber-900/30 dark:text-amber-200" role="alert">
            <p className="font-semibold">The container&apos;s Claude CLI is not logged in.</p>
            <p className="mt-1">
              On the server run <code className="rounded bg-amber-100 px-1 font-mono dark:bg-amber-800/50">claude setup-token</code>,
              put the token in <code className="rounded bg-amber-100 px-1 font-mono dark:bg-amber-800/50">/home/thomaz/paperless/.env</code> as{' '}
              <code className="rounded bg-amber-100 px-1 font-mono dark:bg-amber-800/50">CLAUDE_CODE_OAUTH_TOKEN</code>, then{' '}
              <code className="rounded bg-amber-100 px-1 font-mono dark:bg-amber-800/50">docker compose up -d paperless-gpt</code>.
            </p>
          </div>
        )}

        {testResult && (
          <div
            className={`mt-4 text-sm ${testResult.ok ? 'text-green-700 dark:text-green-400' : 'text-red-700 dark:text-red-400'}`}
            role="status"
          >
            {testResult.ok ? (
              <>
                OK
                {typeof testResult.latency_ms === 'number' && <> · {Math.round(testResult.latency_ms)} ms</>}
                {testResult.reply && (
                  <>
                    {' '}
                    · reply: <span className="font-mono">{testResult.reply}</span>
                  </>
                )}
              </>
            ) : (
              <>Test failed: {testResult.error || 'unknown error'}</>
            )}
          </div>
        )}

        <div className="mt-4 flex flex-wrap items-center justify-between gap-3 border-t border-gray-200 pt-4 dark:border-gray-700">
          <div className="flex-1 min-w-[200px]">
            {saveMessage && <p className="text-sm text-green-600 dark:text-green-400">{saveMessage}</p>}
            {saveError && <p className="text-sm text-red-600 dark:text-red-400">{saveError}</p>}
          </div>

          <div className="flex items-center gap-3">
            <button
              type="button"
              onClick={handleTest}
              disabled={!canTest}
              className={`inline-flex items-center gap-2 rounded-lg px-4 py-2 font-medium transition-colors ${
                canTest
                  ? 'bg-gray-200 text-gray-800 hover:bg-gray-300 dark:bg-gray-700 dark:text-gray-100 dark:hover:bg-gray-600'
                  : 'cursor-not-allowed bg-gray-200 text-gray-400 dark:bg-gray-700 dark:text-gray-500'
              }`}
            >
              {testing && <Spinner />}
              {testing ? 'Testing…' : 'Test connection'}
            </button>

            <button
              type="button"
              onClick={handleSave}
              disabled={!hasChanges || saving}
              className={`inline-flex items-center gap-2 rounded-lg px-4 py-2 font-medium transition-colors ${
                hasChanges && !saving
                  ? 'bg-blue-600 text-white hover:bg-blue-700'
                  : 'cursor-not-allowed bg-gray-300 text-gray-500 dark:bg-gray-700 dark:text-gray-500'
              }`}
            >
              {saving && <Spinner />}
              {saving ? 'Applying…' : 'Save & apply'}
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
