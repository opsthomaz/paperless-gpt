// Types and pure helpers for the OCR coverage table. They mirror the backend
// contract of GET /api/ocr/coverage and POST /api/ocr/retranscribe.

export type CoverageStatus =
  | "complete"
  | "incomplete"
  | "never"
  | "legacy"
  | "failed";

export interface CoverageEntry {
  document_id: number;
  title: string;
  /** paperless-ngx's page count; null when it does not report one. */
  page_count: number | null;
  stored_pages: number;
  pages_missing: boolean;
  complete_tag: boolean;
  fail_tag: boolean;
  /** The document carries the OCR trigger tag: it waits in the queue. */
  queued: boolean;
  status: CoverageStatus;
  reason?: string;
  last_run_at?: string;
  last_run_status?: string;
  /** Set while a re-transcription request is pending. */
  requeue_classify?: boolean;
}

export interface CoverageResponse {
  documents: CoverageEntry[];
  total: number;
  summary: Record<CoverageStatus, number>;
  pages_missing: number;
  ocr_complete_tag: string;
  auto_tag: string;
  fail_tag: string;
  classify_default: boolean;
}

export interface RetranscribeResult {
  document_id: number;
  queued: boolean;
  error?: string;
}

export const statusLabels: Record<CoverageStatus, string> = {
  complete: "Complete",
  incomplete: "Incomplete",
  never: "Never transcribed",
  legacy: "Earlier version",
  failed: "Failed",
};

/** What the status means, for the tooltip. */
export const statusHelp: Record<CoverageStatus, string> = {
  complete: "Every page has a stored transcription.",
  incomplete: "The latest run stored fewer pages than the PDF has.",
  never: "No page of this document is stored.",
  legacy:
    "Only pages stored by an earlier version exist. They cannot be checked page by page.",
  failed: "OCR was given up on, or the latest run failed.",
};

/** Documents that are not complete, the ones with missing pages first. */
export function documentsToReview(
  documents: CoverageEntry[],
  onlyMissingPages: boolean
): CoverageEntry[] {
  const rank = (entry: CoverageEntry): number => {
    if (entry.pages_missing && entry.complete_tag) return 0; // marked complete, but pages are missing
    if (entry.status === "failed") return 1;
    if (entry.pages_missing) return 2;
    return 3;
  };
  return documents
    .filter((entry) => entry.status !== "complete")
    .filter((entry) => !onlyMissingPages || entry.pages_missing)
    .sort((a, b) => rank(a) - rank(b) || a.document_id - b.document_id);
}

/** "4 of 10", "4 of ?" or "–". */
export function pagesLabel(entry: CoverageEntry): string {
  if (entry.page_count === null || entry.page_count === undefined) {
    return entry.stored_pages > 0 ? `${entry.stored_pages} of ?` : "–";
  }
  return `${entry.stored_pages} of ${entry.page_count}`;
}

/** The number of pages a re-transcription of the selection has to process. */
export function selectedPageTotal(
  documents: CoverageEntry[],
  selected: ReadonlySet<number>
): number {
  return documents
    .filter((entry) => selected.has(entry.document_id))
    .reduce((sum, entry) => sum + (entry.page_count ?? 0), 0);
}

/** One line that says what a finished re-transcription request did. */
export function retranscribeSummary(
  results: RetranscribeResult[],
  classify: boolean
): string {
  const queued = results.filter((result) => result.queued).length;
  const failed = results.length - queued;
  const what = classify ? "text and metadata" : "text only";
  const base = `${queued} ${queued === 1 ? "document" : "documents"} queued for transcription (${what}).`;
  return failed > 0
    ? `${base} ${failed} could not be queued.`
    : base;
}
