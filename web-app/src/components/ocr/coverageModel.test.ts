import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  documentsToReview,
  pagesLabel,
  retranscribeSummary,
  selectedPageTotal,
  type CoverageEntry,
} from "./coverageModel.ts";

const entry = (overrides: Partial<CoverageEntry>): CoverageEntry => ({
  document_id: 1,
  title: "Document",
  page_count: 3,
  stored_pages: 3,
  pages_missing: false,
  complete_tag: false,
  fail_tag: false,
  queued: false,
  status: "complete",
  ...overrides,
});

describe("documentsToReview", () => {
  const documents = [
    entry({ document_id: 1, status: "complete", complete_tag: true }),
    entry({ document_id: 2, status: "legacy", stored_pages: 3 }),
    entry({ document_id: 3, status: "never", stored_pages: 0, pages_missing: true }),
    entry({ document_id: 4, status: "failed", stored_pages: 1, pages_missing: true, fail_tag: true }),
    entry({ document_id: 5, status: "legacy", page_count: 10, stored_pages: 4, pages_missing: true, complete_tag: true }),
    entry({ document_id: 6, status: "incomplete", page_count: 5, stored_pages: 2, pages_missing: true }),
  ];

  it("leaves complete documents out", () => {
    const ids = documentsToReview(documents, false).map((d) => d.document_id);
    assert.ok(!ids.includes(1));
    assert.equal(ids.length, 5);
  });

  it("puts documents first that are marked complete but miss pages", () => {
    const ids = documentsToReview(documents, false).map((d) => d.document_id);
    assert.deepEqual(ids, [5, 4, 3, 6, 2]);
  });

  it("can show only the documents with missing pages", () => {
    const ids = documentsToReview(documents, true).map((d) => d.document_id);
    assert.deepEqual(ids, [5, 4, 3, 6]);
  });

  it("does not change the list it was given", () => {
    const before = documents.map((d) => d.document_id);
    documentsToReview(documents, false);
    assert.deepEqual(documents.map((d) => d.document_id), before);
  });
});

describe("pagesLabel", () => {
  it("shows stored against the PDF's pages", () => {
    assert.equal(pagesLabel(entry({ page_count: 10, stored_pages: 4 })), "4 of 10");
  });
  it("says so when paperless-ngx reports no page count", () => {
    assert.equal(pagesLabel(entry({ page_count: null, stored_pages: 2 })), "2 of ?");
    assert.equal(pagesLabel(entry({ page_count: null, stored_pages: 0 })), "–");
  });
});

describe("selectedPageTotal", () => {
  it("adds up the pages of the selected documents", () => {
    const documents = [
      entry({ document_id: 1, page_count: 10 }),
      entry({ document_id: 2, page_count: 41 }),
      entry({ document_id: 3, page_count: null }),
    ];
    assert.equal(selectedPageTotal(documents, new Set([1, 2, 3])), 51);
    assert.equal(selectedPageTotal(documents, new Set()), 0);
  });
});

describe("retranscribeSummary", () => {
  it("says what was queued and how", () => {
    assert.equal(
      retranscribeSummary([{ document_id: 1, queued: true }], false),
      "1 document queued for transcription (text only)."
    );
    assert.equal(
      retranscribeSummary(
        [
          { document_id: 1, queued: true },
          { document_id: 2, queued: true },
          { document_id: 3, queued: false, error: "not found" },
        ],
        true
      ),
      "2 documents queued for transcription (text and metadata). 1 could not be queued."
    );
  });
});
