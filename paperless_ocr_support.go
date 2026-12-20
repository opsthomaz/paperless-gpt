package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// downloadDocumentToFile streams the archive version of a document (the file
// paperless-ngx shows, as DownloadDocumentAsImages uses) into a temporary
// file and returns its path, size and SHA-256. Nothing is held in memory: a
// scanned PDF can be hundreds of megabytes.
func (client *PaperlessClient) downloadDocumentToFile(ctx context.Context, documentID int) (path string, size int64, checksum string, err error) {
	dir := filepath.Join(client.GetCacheFolder(), "ocr-source")
	if err := os.MkdirAll(dir, 0750); err != nil {
		return "", 0, "", err
	}

	resp, err := client.Do(ctx, "GET", fmt.Sprintf("api/documents/%d/download/", documentID), nil)
	if err != nil {
		return "", 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", 0, "", fmt.Errorf("error downloading document %d: %d, %s", documentID, resp.StatusCode, string(body))
	}

	file, err := os.CreateTemp(dir, fmt.Sprintf("document-%d-*", documentID))
	if err != nil {
		return "", 0, "", err
	}
	hash := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(file, hash), resp.Body)
	closeErr := file.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(file.Name())
		return "", 0, "", fmt.Errorf("error downloading document %d: %w", documentID, copyErr)
	}
	return file.Name(), size, hex.EncodeToString(hash.Sum(nil)), nil
}

// OpenOCRPageSource downloads a document and opens it for OCR page by page.
// Pages are rendered on demand, so the caller decides how many are in memory
// at once, and every run renders from the file it has just downloaded: no
// page image of an earlier run or an earlier file can be reused.
func (client *PaperlessClient) OpenOCRPageSource(ctx context.Context, documentID int) (ocrPageSource, error) {
	path, size, checksum, err := client.downloadDocumentToFile(ctx, documentID)
	if err != nil {
		return nil, err
	}

	header := make([]byte, 512)
	n, err := readFileHead(path, header)
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	header = header[:n]

	if isPDFData(header) {
		source, err := newPDFPageSource(ctx, path, checksum)
		if err != nil {
			_ = os.Remove(path)
			return nil, err
		}
		return source, nil
	}

	// Not a PDF: with PAPERLESS_ARCHIVE_FILE_GENERATION=never paperless-ngx
	// serves the original file, which may be an image or another type.
	defer os.Remove(path)
	mime := describeDownload(header)
	if !strings.HasPrefix(mime, "image/") {
		return nil, fmt.Errorf("document %d download is %s (%d bytes), not a PDF (hint: with PAPERLESS_ARCHIVE_FILE_GENERATION=never paperless-ngx serves the original file); image OCR mode supports images, PDF modes require a PDF", documentID, mime, size)
	}
	log.Warnf("Document %d download is %s, not a PDF; processing as a single image", documentID, mime)
	// #nosec G304 -- path is the temporary file written above.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	jpegData, err := normalizeOriginalImage(documentID, data)
	if err != nil {
		return nil, err
	}
	return &singleImagePageSource{jpeg: jpegData, checksum: checksum}, nil
}

func readFileHead(path string, buf []byte) (int, error) {
	// #nosec G304 -- path is a temporary file written by this package.
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	n, err := io.ReadFull(file, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
	}
	return n, err
}

// coverageDocument is what the coverage check needs to know about a document
// in paperless-ngx.
type coverageDocument struct {
	ID        int    `json:"id"`
	Title     string `json:"title"`
	Tags      []int  `json:"tags"`
	PageCount *int   `json:"page_count"`
}

// coverageListPageSize is how many documents one list request asks for.
const coverageListPageSize = 100

// ListDocumentsForCoverage returns id, title, tags and page count of every
// document, with a few list requests instead of one request per document. It
// asks paperless-ngx for those fields only; a version that ignores the fields
// parameter answers with whole documents, which decode just the same.
func (client *PaperlessClient) ListDocumentsForCoverage(ctx context.Context) ([]coverageDocument, error) {
	var documents []coverageDocument
	for page := 1; ; page++ {
		path := fmt.Sprintf("api/documents/?page=%d&page_size=%d&ordering=id&fields=id,title,tags,page_count&truncate_content=true", page, coverageListPageSize)
		resp, err := client.Do(ctx, "GET", path, nil)
		if err != nil {
			return nil, fmt.Errorf("error listing documents: %w", err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("error listing documents: %w", readErr)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("error listing documents: status=%d", resp.StatusCode)
		}
		var list struct {
			Next    *string            `json:"next"`
			Results []coverageDocument `json:"results"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("error listing documents: %w", err)
		}
		documents = append(documents, list.Results...)
		if list.Next == nil || *list.Next == "" || len(list.Results) == 0 {
			return documents, nil
		}
		// A server that keeps returning a next link would loop forever.
		if page >= 10000 {
			return nil, fmt.Errorf("error listing documents: more than %d pages of results", page)
		}
	}
}
