// UndoCard.tsx
import React, { useState } from 'react';
import { Tooltip } from 'react-tooltip';
import Button from './ui/Button';
import { HistoryEntry, truncationNote, undoButtonState } from './historyEntry';

interface ModificationProps extends HistoryEntry {
  onUndo: (id: number) => void;
  paperlessUrl: string;
  /** Why the last undo of this entry was refused or failed. */
  undoError?: string;
}

const formatDate = (dateString: string | null): string => {
  if (!dateString) return '';

  try {
    const date = new Date(dateString);
    // Check if date is valid
    if (isNaN(date.getTime())) {
      return 'Invalid date';
    }
    return `${date.getFullYear()}-${String(date.getMonth() + 1).padStart(2, '0')}-${String(date.getDate()).padStart(2, '0')} ${String(date.getHours()).padStart(2, '0')}:${String(date.getMinutes()).padStart(2, '0')}`;
  } catch {
    return 'Invalid date';
  }
};

const buildPaperlessUrl = (paperlessUrl: string, documentId: number): string => {
  return `${paperlessUrl}/documents/${documentId}/details`;
};

const shouldWrapValue = (field: string): boolean => {
  return field.toLowerCase() === 'tags' || field.toLowerCase() === 'summary';
};

const valueLayoutClass = (field: string): string => {
  if (field.toLowerCase() === 'tags') {
    return 'break-all whitespace-normal wrap-anywhere';
  }
  if (field.toLowerCase() === 'summary') {
    return 'wrap-break-word whitespace-pre-wrap wrap-anywhere';
  }
  return 'truncate overflow-hidden whitespace-nowrap';
};

const UndoCard: React.FC<ModificationProps> = ({
  ID,
  DocumentID,
  DateChanged,
  ModField,
  PreviousValue,
  NewValue,
  Undone,
  UndoneDate,
  PreviousLength,
  NewLength,
  PreviousTruncated,
  NewTruncated,
  Undoable,
  UndoBlockedReason,
  onUndo,
  paperlessUrl,
  undoError,
}) => {
  const undoState = undoButtonState({ Undone, Undoable, UndoBlockedReason });
  // The list carries only the start of a long value; the whole entry is
  // fetched when asked for.
  const [fullValues, setFullValues] = useState<{ previous: string; next: string } | null>(null);
  const [fullError, setFullError] = useState<string | null>(null);
  const previousNote = fullValues ? '' : truncationNote(PreviousValue.length, PreviousLength, PreviousTruncated);
  const newNote = fullValues ? '' : truncationNote(NewValue.length, NewLength, NewTruncated);

  const loadFullValues = async () => {
    setFullError(null);
    try {
      const response = await fetch(`./api/modifications/${ID}`);
      if (!response.ok) {
        throw new Error(`Failed to load the full values (HTTP ${response.status})`);
      }
      const entry = await response.json();
      setFullValues({ previous: entry.PreviousValue ?? '', next: entry.NewValue ?? '' });
    } catch (err) {
      setFullError(err instanceof Error ? err.message : 'Failed to load the full values');
    }
  };

  const parseTags = (value: string): string[] | null => {
    if (!value) return [];
    try {
      const parsed = JSON.parse(value);
      if (Array.isArray(parsed)) return parsed.map(String);
      return null;
    } catch {
      // Fall through to legacy Go fmt.Sprintf("%v") format, e.g. "[a b]" or "[3 2]"
    }
    const trimmed = value.trim();
    if (trimmed.startsWith('[') && trimmed.endsWith(']')) {
      const inner = trimmed.slice(1, -1).trim();
      if (!inner) return [];
      return inner.split(/\s+/);
    }
    return null;
  };

  const formatValue = (value: string, field: string) => {
    if (field === 'tags') {
      const tags = parseTags(value);
      if (tags !== null) {
        return (
          <div className="flex min-w-0 flex-wrap gap-1">
            {tags.map((tag, i) => (
              <span
                key={`${tag}-${i}`}
                className="max-w-full break-all rounded-full bg-blue-100 px-2.5 py-0.5 text-xs font-medium text-blue-800 dark:bg-blue-900 dark:text-blue-200"
              >
                {tag}
              </span>
            ))}
          </div>
        );
      }
      return value;
    } else if (field.toLowerCase().includes('date')) {
      return formatDate(value);
    }
    return value;
  };

  return (
    <article className="undo-card relative min-w-0 rounded-md border border-line bg-surface p-4 shadow-card">
      <div className="flex min-w-0 flex-col gap-4 sm:grid sm:grid-cols-[minmax(0,1fr)_auto] sm:items-stretch">
        <div className="undo-card__content min-w-0">
          <div className="undo-card__metadata mb-4 grid min-w-0 grid-cols-1 gap-3 sm:grid-cols-3 sm:gap-4">
            <div className="min-w-0">
              <div className="text-xs uppercase text-gray-500 dark:text-gray-400 font-semibold mb-1">
                Date Modified
              </div>
              <div className="wrap-break-word text-sm text-gray-700 dark:text-gray-300">
                {DateChanged && formatDate(DateChanged)}
              </div>
            </div>
            <div className="min-w-0">
              <a
                href={buildPaperlessUrl(paperlessUrl, DocumentID)}
                target="_blank"
                rel="noopener noreferrer"
                className="block min-w-0 text-blue-500 hover:text-blue-600 dark:text-blue-400 dark:hover:text-blue-300"
              >
                <div className="text-xs uppercase text-gray-500 dark:text-gray-400 font-semibold mb-1">
                  Document ID
                </div>
                <div className="text-sm text-gray-700 dark:text-gray-300">
                  {DocumentID}
                </div>
              </a>
            </div>

            <div className="min-w-0">
              <div className="text-xs uppercase text-gray-500 dark:text-gray-400 font-semibold mb-1">
                Modified Field
              </div>
              <div className="wrap-break-word text-sm text-gray-700 dark:text-gray-300">
                {ModField}
              </div>
            </div>
          </div>
          <div className="undo-card__values min-w-0">
            <div className="space-y-2">
              <div className={`grid min-w-0 grid-cols-[auto_minmax(0,1fr)] gap-1 text-sm ${Undone ? 'line-through' : ''}`}>
                <span className="text-red-500 dark:text-red-400">Previous:</span>
                <span
                  className={`group relative min-w-0 max-w-full text-gray-600 dark:text-gray-300 ${valueLayoutClass(ModField)}`}
                  { // Add a tooltip when a single-line value is too long.
                    ...(!shouldWrapValue(ModField) && PreviousValue.length > 100 ? {
                    'data-tooltip-id': `tooltip-${ID}-prev`
                  } : {})}
                >
                  {formatValue(PreviousValue, ModField)}
                </span>
              </div>
              <div className={`grid min-w-0 grid-cols-[auto_minmax(0,1fr)] gap-1 text-sm ${Undone ? 'line-through' : ''}`}>
                <span className="text-green-500 dark:text-green-400">New:</span>
                <span
                  className={`group relative min-w-0 max-w-full text-gray-600 dark:text-gray-300 ${valueLayoutClass(ModField)}`}
                  { // Add a tooltip when a single-line value is too long.
                    ...(!shouldWrapValue(ModField) && NewValue.length > 100 ? {
                    'data-tooltip-id': `tooltip-${ID}-new`
                  } : {})}
                >
                  {formatValue(NewValue, ModField)}
                </span>
              </div>
            </div>
            <Tooltip 
              id={`tooltip-${ID}-prev`} 
              place="bottom"
              className="flex-wrap"
              style={{
                flexWrap: 'wrap',
                wordWrap: 'break-word',
                zIndex: 10,
                whiteSpace: 'pre-line',
                textAlign: 'left',
              }}
            >
              {PreviousValue}
            </Tooltip>
            <Tooltip 
              id={`tooltip-${ID}-new`} 
              place="bottom"
              className="flex-wrap"
              style={{
                flexWrap: 'wrap',
                wordWrap: 'break-word',
                zIndex: 10,
                whiteSpace: 'pre-line',
                textAlign: 'left',
              }}
            >
              {NewValue}
            </Tooltip>
            {(previousNote || newNote) && (
              <div className="mt-2 text-xs text-gray-500 dark:text-gray-400">
                {previousNote || newNote}{' '}
                <button
                  type="button"
                  onClick={loadFullValues}
                  className="text-blue-500 underline hover:text-blue-600 dark:text-blue-400 dark:hover:text-blue-300"
                >
                  Show the full text
                </button>
                {fullError && <span className="ml-2 text-red-500 dark:text-red-400">{fullError}</span>}
              </div>
            )}
            {fullValues && (
              <div className="mt-3 grid min-w-0 gap-3 md:grid-cols-2">
                <div className="min-w-0">
                  <div className="mb-1 text-xs font-semibold uppercase text-red-500 dark:text-red-400">Previous (full)</div>
                  <pre className="max-h-96 overflow-auto whitespace-pre-wrap wrap-break-word rounded-sm border border-line p-2 text-xs text-gray-700 dark:text-gray-300">{fullValues.previous}</pre>
                </div>
                <div className="min-w-0">
                  <div className="mb-1 text-xs font-semibold uppercase text-green-500 dark:text-green-400">New (full)</div>
                  <pre className="max-h-96 overflow-auto whitespace-pre-wrap wrap-break-word rounded-sm border border-line p-2 text-xs text-gray-700 dark:text-gray-300">{fullValues.next}</pre>
                </div>
              </div>
            )}
          </div>
        </div>
        <div className="undo-card__action flex min-w-0 flex-col items-stretch justify-center gap-2 border-t border-line pt-4 sm:w-44 sm:border-l sm:border-t-0 sm:pl-4 sm:pt-0">
          <Button
            type="button"
            onClick={() => onUndo(ID)}
            disabled={undoState.disabled}
            variant={undoState.disabled ? 'secondary' : 'primary'}
            className="h-auto min-h-9 w-full wrap-break-word py-2 text-center sm:w-40"
            title={undoState.reason || undefined}
            aria-label={Undone ? `Undone on ${formatDate(UndoneDate)}` : undoState.reason ? `Undo not available for the ${ModField} change of document ${DocumentID}. ${undoState.reason}` : `Undo ${ModField} change for document ${DocumentID}`}
          >
            {Undone ? (
              <span className="flex min-w-0 flex-col items-center leading-tight">
                <span className="block text-xs">Undone on</span>
                <span className="block text-xs">{formatDate(UndoneDate)}</span>
              </span>
            ) : (
              'Undo'
            )}
          </Button>
          {undoState.reason && (
            <p className="undo-card__blocked wrap-break-word text-xs text-gray-500 dark:text-gray-400 sm:w-40">
              {undoState.reason}
            </p>
          )}
          {undoError && !Undone && (
            <p role="alert" className="undo-card__error wrap-break-word text-xs text-red-500 dark:text-red-400 sm:w-40">
              {undoError}
            </p>
          )}
        </div>
      </div>
    </article>
  );
};

export default UndoCard;
