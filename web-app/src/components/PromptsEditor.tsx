import React, { useCallback, useEffect, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { fetchErrorMessage } from '../apiError';

// Global prompt files that AI workflows can replace with their own version,
// keyed by file name, valued by the workflow prompt key.
const WORKFLOW_PROMPT_KEYS: Record<string, string> = {
  'title_prompt.tmpl': 'title_prompt',
  'tag_prompt.tmpl': 'tag_prompt',
  'correspondent_prompt.tmpl': 'correspondent_prompt',
  'document_type_prompt.tmpl': 'document_type_prompt',
  'created_date_prompt.tmpl': 'date_prompt',
  'custom_field_prompt.tmpl': 'custom_field_prompt',
  'ocr_prompt.tmpl': 'ocr_prompt',
};

interface WorkflowSummary {
  id: string;
  name: string;
  prompts?: Record<string, string>;
}

const PromptsEditor: React.FC = () => {
  const [prompts, setPrompts] = useState<Record<string, string>>({});
  const [selectedPrompt, setSelectedPrompt] = useState<string>('');
  // Edits that are not saved yet, by file name. Kept per file, so looking at
  // another prompt and coming back loses nothing.
  const [drafts, setDrafts] = useState<Record<string, string>>({});
  const [isLoading, setIsLoading] = useState<boolean>(true);
  const [isSaving, setIsSaving] = useState<boolean>(false);
  // Two different failures: without the list there is nothing to edit; a
  // failed save must leave the editor, and the text in it, on screen.
  const [loadError, setLoadError] = useState<string | null>(null);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [successMessage, setSuccessMessage] = useState<string | null>(null);
  const [workflows, setWorkflows] = useState<WorkflowSummary[]>([]);
  const [loadAttempt, setLoadAttempt] = useState(0);
  const editorRef = useRef<HTMLDivElement>(null);

  const content = drafts[selectedPrompt] ?? prompts[selectedPrompt] ?? '';
  const isDirty =
    selectedPrompt !== '' &&
    selectedPrompt in drafts &&
    drafts[selectedPrompt] !== prompts[selectedPrompt];
  const unsaved = Object.keys(drafts).filter((name) => drafts[name] !== prompts[name]);

  useEffect(() => {
    fetch('./api/workflows')
      .then((res) => (res.ok ? res.json() : []))
      .then((data) => setWorkflows(Array.isArray(data) ? data : []))
      .catch(() => setWorkflows([]));
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    fetch('./api/prompts', { signal: controller.signal })
      .then(async (res) => {
        if (!res.ok) {
          throw new Error(await fetchErrorMessage(res, 'Could not load the prompts.'));
        }
        return res.json();
      })
      .then((data) => {
        setPrompts(data);
        setSelectedPrompt((current) => current || Object.keys(data).sort()[0] || '');
        setIsLoading(false);
      })
      .catch((err) => {
        if (err.name === 'AbortError') return;
        setLoadError(err.message || 'Could not load the prompts.');
        setIsLoading(false);
      });
    return () => controller.abort();
  }, [loadAttempt]);

  // The success note goes away by itself; an error stays until the next
  // attempt, so it cannot be missed.
  useEffect(() => {
    if (!successMessage) return;
    const timer = setTimeout(() => setSuccessMessage(null), 3000);
    return () => clearTimeout(timer);
  }, [successMessage]);

  // Leaving or reloading the page with unsaved edits asks first.
  const hasUnsaved = unsaved.length > 0;
  useEffect(() => {
    if (!hasUnsaved) return;
    const warn = (e: BeforeUnloadEvent) => {
      e.preventDefault();
    };
    window.addEventListener('beforeunload', warn);
    return () => window.removeEventListener('beforeunload', warn);
  }, [hasUnsaved]);

  const handleSave = useCallback(() => {
    if (!selectedPrompt || !isDirty) return;
    const filename = selectedPrompt;
    const saved = content;

    setIsSaving(true);
    setSaveError(null);
    setSuccessMessage(null);
    fetch('./api/prompts', {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
      },
      body: JSON.stringify({
        filename,
        content: saved,
      }),
    })
      .then(async (res) => {
        if (!res.ok) {
          throw new Error(await fetchErrorMessage(res, 'Could not save the prompt.'));
        }
        return res.json();
      })
      .then(() => {
        setPrompts((prev) => ({ ...prev, [filename]: saved }));
        // Keep what was typed while the request was on its way.
        setDrafts((prev) => {
          if (prev[filename] !== saved) return prev;
          const rest = { ...prev };
          delete rest[filename];
          return rest;
        });
        setSuccessMessage('Prompt saved successfully!');
      })
      .catch((err) => {
        setSaveError(
          err instanceof TypeError
            ? 'Could not save the prompt: the paperless-gpt backend did not answer.'
            : err.message || 'Could not save the prompt.'
        );
      })
      .finally(() => setIsSaving(false));
  }, [content, isDirty, selectedPrompt]);

  // Ctrl/Cmd+S saves while the focus is in the editor, and only then: the
  // other panels on the Settings page have their own save buttons.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      const isModS = (e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 's';
      if (!isModS) return;
      if (!editorRef.current?.contains(document.activeElement)) return;
      e.preventDefault();
      if (!isSaving) handleSave();
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [handleSave, isSaving]);

  if (isLoading) {
    return <div className="p-4" role="status">Loading prompts...</div>;
  }

  if (loadError) {
    return (
      <div className="p-4" role="alert">
        <p className="text-red-500">{loadError}</p>
        <button
          type="button"
          onClick={() => {
            setIsLoading(true);
            setLoadError(null);
            setLoadAttempt((n) => n + 1);
          }}
          className="mt-3 rounded-md bg-gray-200 px-4 py-2 text-sm font-medium text-gray-800 dark:bg-gray-700 dark:text-gray-200"
        >
          Try again
        </button>
      </div>
    );
  }

  return (
    <div ref={editorRef} className="p-6 bg-gray-100 dark:bg-gray-900">
      <h1 className="text-3xl font-bold mb-6 text-gray-800 dark:text-gray-200">Edit Prompts</h1>

      {successMessage && (
        <div className="fixed bottom-4 right-4 bg-green-500 text-white px-6 py-3 rounded-lg shadow-lg" role="status">
          <span className="block sm:inline">{successMessage}</span>
        </div>
      )}

      {saveError && (
        <div className="bg-red-100 border border-red-400 text-red-700 px-4 py-3 rounded-sm relative mb-4 flex items-start justify-between gap-3" role="alert">
          <span>{saveError} Your text is still in the editor.</span>
          <button type="button" className="shrink-0 underline" onClick={() => setSaveError(null)}>
            Dismiss
          </button>
        </div>
      )}

      <div className="grid grid-cols-1 md:grid-cols-3 gap-6">
        <div className="md:col-span-1">
          <div className="bg-white dark:bg-gray-800 rounded-lg shadow-sm p-4">
            <h2 className="text-xl font-semibold mb-4 text-gray-700 dark:text-gray-300">Available Prompts</h2>
            <ul>
              {Object.keys(prompts).sort().map((filename) => (
                <li key={filename}>
                  <button
                    type="button"
                    aria-current={selectedPrompt === filename ? 'true' : undefined}
                    className={`w-full p-2 rounded-sm text-left transition-colors duration-200 ${selectedPrompt === filename ? 'bg-blue-500 text-white' : 'hover:bg-gray-200 dark:hover:bg-gray-700 text-gray-800 dark:text-gray-300'}`}
                    onClick={() => {
                      setSelectedPrompt(filename);
                      setSaveError(null);
                    }}
                  >
                    {filename.replace(/_/g, ' ').replace('.tmpl', '')}
                    {unsaved.includes(filename) && (
                      <span className="ml-2 text-xs font-semibold" title="Not saved yet">
                        • unsaved
                      </span>
                    )}
                  </button>
                </li>
              ))}
            </ul>
          </div>
        </div>

        <div className="md:col-span-2">
          {selectedPrompt ? (
            <div className="bg-white dark:bg-gray-800 rounded-lg shadow-sm p-4">
              <h2 className="text-xl font-semibold mb-4 text-gray-700 dark:text-gray-300">
                Editing: <span className="font-mono text-blue-600 dark:text-blue-400">{selectedPrompt}</span>
              </h2>
              {WORKFLOW_PROMPT_KEYS[selectedPrompt] && (() => {
                const key = WORKFLOW_PROMPT_KEYS[selectedPrompt];
                const own = workflows.filter((w) => !!w.prompts?.[key]?.trim());
                return (
                  <p className="mb-3 rounded-md bg-gray-100 dark:bg-gray-700 px-3 py-2 text-sm text-gray-700 dark:text-gray-300">
                    This is the <strong>global</strong> prompt. It is used by the default AUTO_TAG
                    processing and by every{' '}
                    <Link to="/workflows" className="text-blue-600 dark:text-blue-400 hover:underline">AI workflow</Link>{' '}
                    without its own version of it.
                    {own.length > 0 && (
                      <> Not used by {own.map((w) => w.name || w.id).join(', ')}, which {own.length === 1 ? 'has its' : 'have their'} own.</>
                    )}
                  </p>
                );
              })()}
              <textarea
                aria-label={`Content of ${selectedPrompt}`}
                className="w-full h-96 p-3 border border-gray-300 dark:border-gray-600 rounded-md font-mono text-sm bg-gray-50 dark:bg-gray-700 text-gray-900 dark:text-gray-200 focus:ring-2 focus:ring-blue-500 focus:border-transparent transition"
                value={content}
                onChange={(e) => {
                  const value = e.target.value;
                  setDrafts((prev) => ({ ...prev, [selectedPrompt]: value }));
                }}
              />
              <div className="flex items-center justify-end gap-4 mt-6">
                {isDirty && !isSaving && (
                  <button
                    type="button"
                    className="text-sm text-gray-600 underline dark:text-gray-400"
                    onClick={() =>
                      setDrafts((prev) => {
                        const rest = { ...prev };
                        delete rest[selectedPrompt];
                        return rest;
                      })
                    }
                  >
                    Discard changes
                  </button>
                )}
                <button
                  type="button"
                  onClick={handleSave}
                  disabled={isSaving || !isDirty}
                  aria-busy={isSaving}
                  className={`px-6 py-2 rounded-md font-semibold focus:outline-hidden focus:ring-2 focus:ring-offset-2 transition-transform transform ${
                    isSaving || !isDirty
                      ? 'bg-blue-400 text-white cursor-not-allowed'
                      : 'bg-blue-600 text-white hover:bg-blue-700 hover:scale-105 focus:ring-blue-500'
                  }`}
                >
                  {isSaving ? 'Saving…' : 'Save Changes'}
                </button>
              </div>
            </div>
          ) : (
            <div className="flex items-center justify-center h-full bg-white dark:bg-gray-800 rounded-lg shadow-sm p-4 text-gray-500 dark:text-gray-400">
              <p>Select a prompt from the list to start editing.</p>
            </div>
          )}
        </div>
      </div>
    </div>
  );
};

export default PromptsEditor;
