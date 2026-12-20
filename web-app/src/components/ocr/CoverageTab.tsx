import { ArrowPathIcon } from "@heroicons/react/24/outline";
import classNames from "classnames";
import React, { useCallback, useEffect, useMemo, useState } from "react";
import Button from "../ui/Button";
import Modal from "../ui/Modal";
import { fetchCoverage, retranscribeDocuments } from "./api";
import {
  CoverageEntry,
  CoverageResponse,
  CoverageStatus,
  documentsToReview,
  pagesLabel,
  retranscribeSummary,
  selectedPageTotal,
  statusHelp,
  statusLabels,
} from "./coverageModel";

interface CoverageTabProps {
  onToast: (message: string) => void;
}

const statusClasses: Record<CoverageStatus, string> = {
  complete: "bg-pos-tint text-pos",
  incomplete: "bg-warn-tint text-warn",
  never: "bg-surface-2 text-muted",
  legacy: "bg-surface-2 text-muted",
  failed: "bg-neg-tint text-neg",
};

/**
 * OCR coverage: for every document in paperless-ngx, the PDF's page count
 * against the pages with a stored transcription. Lists the documents that are
 * not complete and puts chosen ones back into the OCR queue.
 */
const CoverageTab: React.FC<CoverageTabProps> = ({ onToast }) => {
  const [coverage, setCoverage] = useState<CoverageResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [onlyMissingPages, setOnlyMissingPages] = useState(false);
  const [selected, setSelected] = useState<Set<number>>(new Set());
  const [showConfirm, setShowConfirm] = useState(false);
  const [classify, setClassify] = useState(false);
  const [submitting, setSubmitting] = useState(false);

  const load = useCallback(() => {
    setLoading(true);
    fetchCoverage()
      .then((data) => {
        setCoverage(data);
        setError(null);
      })
      .catch((err) => {
        console.error("Failed to load OCR coverage:", err);
        setError("Could not load the coverage check.");
      })
      .finally(() => setLoading(false));
  }, []);

  useEffect(() => load(), [load]);

  const rows = useMemo(
    () => (coverage ? documentsToReview(coverage.documents, onlyMissingPages) : []),
    [coverage, onlyMissingPages]
  );
  // A selection only ever names rows that are shown.
  const selectedShown = useMemo(
    () => rows.filter((row) => selected.has(row.document_id)),
    [rows, selected]
  );
  const allSelected = rows.length > 0 && selectedShown.length === rows.length;

  const toggle = (id: number) =>
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) {
        next.delete(id);
      } else {
        next.add(id);
      }
      return next;
    });

  const toggleAll = () =>
    setSelected(allSelected ? new Set() : new Set(rows.map((row) => row.document_id)));

  const openConfirm = () => {
    setClassify(coverage?.classify_default ?? false);
    setShowConfirm(true);
  };

  const submit = async () => {
    setSubmitting(true);
    setError(null);
    try {
      const results = await retranscribeDocuments(
        selectedShown.map((row) => row.document_id),
        classify
      );
      const failed = results.filter((result) => !result.queued);
      onToast(retranscribeSummary(results, classify));
      if (failed.length > 0) {
        setError(
          `Could not queue: ${failed
            .map((result) => `#${result.document_id} (${result.error || "unknown error"})`)
            .join(", ")}`
        );
      }
      setSelected(new Set());
      setShowConfirm(false);
      load();
    } catch (err) {
      console.error("Queueing the re-transcription failed:", err);
      setShowConfirm(false);
      setError("Queueing the re-transcription failed — nothing was changed.");
    } finally {
      setSubmitting(false);
    }
  };

  const summary = coverage?.summary;
  const selectedPages = selectedPageTotal(rows, new Set(selectedShown.map((row) => row.document_id)));

  return (
    <div>
      <section
        aria-label="Coverage summary"
        className="rounded-lg border border-line bg-surface p-4"
      >
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="min-w-0">
            <h2 className="text-sm font-medium">Page coverage</h2>
            <p className="mt-0.5 text-sm text-muted">
              The page count of every document in paperless-ngx against the
              pages that have a stored transcription. A document is complete
              only when every page has one.
            </p>
          </div>
          <Button size="sm" variant="secondary" onClick={load} loading={loading}>
            {!loading && <ArrowPathIcon className="h-4 w-4" aria-hidden="true" />}
            Check again
          </Button>
        </div>
        {coverage && summary && (
          <dl className="mt-3 flex flex-wrap gap-x-6 gap-y-1 text-sm tabular-nums">
            <div className="flex gap-1.5">
              <dt className="text-muted">Documents</dt>
              <dd className="font-medium">{coverage.total}</dd>
            </div>
            {(Object.keys(statusLabels) as CoverageStatus[]).map((status) => (
              <div key={status} className="flex gap-1.5" title={statusHelp[status]}>
                <dt className="text-muted">{statusLabels[status]}</dt>
                <dd className="font-medium">{summary[status] ?? 0}</dd>
              </div>
            ))}
            <div className="flex gap-1.5" title="Fewer pages are stored than the PDF has.">
              <dt className="text-muted">With missing pages</dt>
              <dd className={classNames("font-medium", coverage.pages_missing > 0 && "text-warn")}>
                {coverage.pages_missing}
              </dd>
            </div>
          </dl>
        )}
      </section>

      {error && (
        <p role="alert" className="mt-4 rounded-md border border-neg bg-neg-tint px-3 py-2 text-sm text-neg">
          {error}
        </p>
      )}

      {!coverage ? (
        !error && (
          <div className="mt-4 space-y-2" aria-busy="true">
            {[0, 1, 2].map((i) => (
              <div key={i} className="h-12 animate-pulse rounded-lg border border-line bg-surface" />
            ))}
            <span className="sr-only">Checking coverage…</span>
          </div>
        )
      ) : (
        <>
          <div className="mt-4 flex flex-wrap items-center justify-between gap-3">
            <label className="flex items-center gap-2 text-sm text-muted">
              <input
                type="checkbox"
                checked={onlyMissingPages}
                onChange={(e) => setOnlyMissingPages(e.target.checked)}
                className="h-4 w-4 rounded-sm border-line"
              />
              Only documents with missing pages
            </label>
            <div className="flex items-center gap-3">
              <span className="text-sm tabular-nums text-muted" role="status">
                {selectedShown.length > 0
                  ? `${selectedShown.length} selected · ${selectedPages} pages`
                  : `${rows.length} not complete`}
              </span>
              <Button
                size="sm"
                variant="primary"
                disabled={selectedShown.length === 0}
                onClick={openConfirm}
              >
                Transcribe again…
              </Button>
            </div>
          </div>

          {rows.length === 0 ? (
            <div className="mt-4 rounded-lg border border-line bg-surface p-8 text-center">
              <h2 className="text-base font-medium">
                {onlyMissingPages ? "No document is missing pages" : "Every document is complete"}
              </h2>
              <p className="mx-auto mt-2 max-w-md text-sm text-muted">
                {onlyMissingPages
                  ? "Every document has as many stored pages as its PDF has."
                  : "Every page of every document has a stored transcription."}
              </p>
            </div>
          ) : (
            <div className="mt-3 overflow-x-auto rounded-lg border border-line bg-surface">
              <table className="w-full text-left text-sm">
                <thead className="border-b border-line text-xs uppercase tracking-wide text-muted">
                  <tr>
                    <th scope="col" className="w-10 px-3 py-2">
                      <input
                        type="checkbox"
                        aria-label="Select all listed documents"
                        checked={allSelected}
                        onChange={toggleAll}
                        className="h-4 w-4 rounded-sm border-line"
                      />
                    </th>
                    <th scope="col" className="px-3 py-2 font-medium">Document</th>
                    <th scope="col" className="px-3 py-2 font-medium">Pages stored</th>
                    <th scope="col" className="px-3 py-2 font-medium">Status</th>
                    <th scope="col" className="px-3 py-2 font-medium">Notes</th>
                  </tr>
                </thead>
                <tbody>
                  {rows.map((row: CoverageEntry) => (
                    <tr key={row.document_id} className="border-b border-line last:border-b-0">
                      <td className="px-3 py-2">
                        <input
                          type="checkbox"
                          aria-label={`Select document ${row.document_id}`}
                          checked={selected.has(row.document_id)}
                          onChange={() => toggle(row.document_id)}
                          className="h-4 w-4 rounded-sm border-line"
                        />
                      </td>
                      <td className="max-w-xs px-3 py-2">
                        <p className="truncate font-medium" title={row.title}>
                          {row.title || `Document ${row.document_id}`}
                        </p>
                        <p className="text-xs text-faint">#{row.document_id}</p>
                      </td>
                      <td
                        className={classNames(
                          "whitespace-nowrap px-3 py-2 tabular-nums",
                          row.pages_missing && "font-medium text-warn"
                        )}
                      >
                        {pagesLabel(row)}
                      </td>
                      <td className="px-3 py-2">
                        <span
                          title={statusHelp[row.status]}
                          className={classNames(
                            "inline-flex whitespace-nowrap rounded-full px-2 py-0.5 text-xs font-medium",
                            statusClasses[row.status]
                          )}
                        >
                          {statusLabels[row.status]}
                        </span>
                      </td>
                      <td className="max-w-md px-3 py-2 text-xs text-muted">
                        {row.pages_missing && row.complete_tag && (
                          <p className="font-medium text-warn">
                            Marked complete in paperless-ngx, but pages are missing.
                          </p>
                        )}
                        {row.queued && (
                          <p>
                            In the OCR queue
                            {row.requeue_classify !== undefined &&
                              (row.requeue_classify ? " (text and metadata)" : " (text only)")}
                            .
                          </p>
                        )}
                        {row.reason && <p className="wrap-break-word">{row.reason}</p>}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </>
      )}

      <Modal
        open={showConfirm}
        onClose={() => !submitting && setShowConfirm(false)}
        title={`Transcribe ${selectedShown.length} ${selectedShown.length === 1 ? "document" : "documents"} again?`}
      >
        <div className="min-h-0 flex-1 overflow-y-auto px-6 py-4 text-sm">
          <p className="text-muted">
            The selected documents ({selectedPages} pages) go back into the OCR
            queue: the tag{" "}
            <span className="whitespace-nowrap rounded-full bg-primary-tint px-2 py-0.5 text-xs font-medium text-ink">
              {coverage?.auto_tag}
            </span>{" "}
            is added and{" "}
            <span className="whitespace-nowrap rounded-full bg-surface-2 px-2 py-0.5 text-xs font-medium text-ink">
              {coverage?.ocr_complete_tag}
            </span>{" "}
            removed. The text in paperless-ngx is replaced only when every page
            of a document has been transcribed.
          </p>
          <label className="mt-4 flex items-start gap-2">
            <input
              type="checkbox"
              checked={classify}
              onChange={(e) => setClassify(e.target.checked)}
              className="mt-0.5 h-4 w-4 rounded-sm border-line"
            />
            <span>
              <span className="font-medium">Generate metadata again afterwards</span>
              <span className="mt-0.5 block text-xs text-muted">
                Title, tags, correspondent and the other generated fields are
                written anew from the new text. Leave this off to replace the
                text only and keep the metadata as it is.
              </span>
            </span>
          </label>
        </div>
        <div className="flex shrink-0 justify-end gap-2 border-t border-line px-6 py-4">
          <Button variant="secondary" onClick={() => setShowConfirm(false)} disabled={submitting}>
            Cancel
          </Button>
          <Button variant="primary" onClick={submit} loading={submitting}>
            Transcribe again
          </Button>
        </div>
      </Modal>
    </div>
  );
};

export default CoverageTab;
