// Package pdfrender opens PDFs and renders their pages to images.
//
// It uses PDFium (Apache-2.0) through go-pdfium's WebAssembly runtime, so it
// needs neither CGO nor a system library, and it keeps copyleft code out of
// the paperless-gpt binary.
package pdfrender

import (
	"context"
	"fmt"
	"image"
	"image/draw"
	"math"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
)

// maxInstances bounds how many documents are open at the same time; each
// PDFium instance has its own WebAssembly memory.
const maxInstances = 4

// instanceTimeout bounds how long Open waits for a free PDFium instance, even
// when the caller's context has no deadline.
const instanceTimeout = 2 * time.Minute

var (
	poolOnce sync.Once
	pool     pdfium.Pool
	poolErr  error
)

func getPool() (pdfium.Pool, error) {
	poolOnce.Do(func() {
		pool, poolErr = webassembly.Init(webassembly.Config{MinIdle: 0, MaxIdle: 1, MaxTotal: maxInstances})
	})
	return pool, poolErr
}

// Warm initializes the PDFium runtime ahead of the first document, so the
// one-time compilation of the WebAssembly module happens at startup instead of
// on the first render. On a small home server that compilation takes around
// 20 seconds, which is otherwise added to the first OCR run or page preview
// after every restart. Compiling on the machine that runs paperless-gpt also
// lets the compiler use that CPU's features.
//
// It is safe to call concurrently with Open: both share the same one-time
// initialization, so an early Open simply waits for it to finish.
func Warm() error {
	_, err := getPool()
	// Compiling the module leaves a few hundred megabytes of garbage behind.
	// Return it to the operating system now instead of whenever the runtime
	// gets around to it: on a small server that memory is needed elsewhere.
	warmOnce.Do(debug.FreeOSMemory)
	return err
}

var warmOnce sync.Once

// Document is an open PDF. It is not safe for concurrent use.
type Document struct {
	instance pdfium.Pdfium
	doc      references.FPDF_DOCUMENT
	pages    int
	// file is the open source file of a document opened with OpenFile; PDFium
	// reads from it until the document is closed.
	file *os.File
}

// Open parses a PDF held in memory. Waiting for a free PDFium instance stops
// when ctx is done.
func Open(ctx context.Context, data []byte) (*Document, error) {
	return openDocument(ctx, &requests.OpenDocument{File: &data}, nil)
}

// OpenFile parses a PDF stored in a file without loading it into memory:
// PDFium reads the parts it needs from the file while pages are rendered. A
// scanned document of a few hundred megabytes therefore costs neither a copy
// on the Go heap nor one in the renderer's memory. The file must stay in place
// until Close.
func OpenFile(ctx context.Context, path string) (*Document, error) {
	// #nosec G304 -- the path is a temporary file written by the caller.
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening PDF file: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("reading PDF file size: %w", err)
	}
	if info.Size() == 0 {
		_ = file.Close()
		return nil, fmt.Errorf("opening PDF: the file is empty")
	}
	doc, err := openDocument(ctx, &requests.OpenDocument{FileReader: file, FileReaderSize: info.Size()}, file)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return doc, nil
}

func openDocument(ctx context.Context, request *requests.OpenDocument, file *os.File) (*Document, error) {
	// A free instance is handed out without looking at ctx, so a request
	// that is already canceled must not start work.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := getPool()
	if err != nil {
		return nil, fmt.Errorf("initializing PDFium: %w", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, instanceTimeout)
	defer cancel()
	instance, err := p.GetInstanceWithContext(waitCtx)
	if err != nil {
		return nil, fmt.Errorf("getting a PDFium instance: %w", err)
	}
	opened, err := instance.OpenDocument(request)
	if err != nil {
		_ = instance.Close()
		return nil, fmt.Errorf("opening PDF: %w", err)
	}
	count, err := instance.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: opened.Document})
	if err != nil {
		// Best effort: the page-count error is the one worth reporting.
		_, _ = instance.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: opened.Document})
		_ = instance.Close()
		return nil, fmt.Errorf("counting pages: %w", err)
	}
	return &Document{instance: instance, doc: opened.Document, pages: count.PageCount, file: file}, nil
}

// NumPages returns the number of pages.
func (d *Document) NumPages() int { return d.pages }

func (d *Document) page(index int) (requests.Page, error) {
	if index < 0 || index >= d.pages {
		return requests.Page{}, fmt.Errorf("page %d out of range: document has %d pages", index+1, d.pages)
	}
	return requests.Page{ByIndex: &requests.PageByIndex{Document: d.doc, Index: index}}, nil
}

// PageSize returns the size of a page (0-based) in points (1/72 inch).
func (d *Document) PageSize(index int) (width, height float64, err error) {
	page, err := d.page(index)
	if err != nil {
		return 0, 0, err
	}
	size, err := d.instance.GetPageSize(&requests.GetPageSize{Page: page})
	if err != nil {
		return 0, 0, err
	}
	return size.Width, size.Height, nil
}

// RenderDPI renders a page (0-based) with annotations and form-field values
// at the given resolution. Transparent areas are rendered on white, like a
// PDF viewer.
func (d *Document) RenderDPI(index int, dpi float64) (*image.RGBA, error) {
	page, err := d.page(index)
	if err != nil {
		return nil, err
	}
	res, err := d.instance.RenderPageInDPI(&requests.RenderPageInDPI{
		Page:        page,
		DPI:         int(math.Round(dpi)),
		RenderFlags: enums.FPDF_RENDER_FLAG_ANNOT,
		// Draw form fields and their values too; MuPDF did, and filled-in
		// forms must reach OCR.
		RenderForm: true,
		Document:   &d.doc,
	})
	if err != nil {
		return nil, err
	}
	// The pixel buffer belongs to the WebAssembly memory and is only valid
	// until Cleanup, so copy it out first.
	defer res.Cleanup()
	src := res.Result.RenderedImage
	out := image.NewRGBA(src.Bounds())
	if res.Result.HasTransparency {
		draw.Draw(out, out.Bounds(), image.White, image.Point{}, draw.Src)
		draw.Draw(out, out.Bounds(), src, src.Bounds().Min, draw.Over)
	} else {
		draw.Draw(out, out.Bounds(), src, src.Bounds().Min, draw.Src)
	}
	return out, nil
}

// Close releases the document and its PDFium instance.
func (d *Document) Close() error {
	_, err := d.instance.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: d.doc})
	if cerr := d.instance.Close(); err == nil {
		err = cerr
	}
	if d.file != nil {
		if cerr := d.file.Close(); err == nil {
			err = cerr
		}
	}
	return err
}

// PageAnalysis describes what a page already contains, to decide whether it
// needs OCR at all.
type PageAnalysis struct {
	// Text is the page's extractable text, as a PDF viewer would copy it.
	Text string
	// ImageCoverage is the share of the page area covered by image objects
	// (0..1, overlaps counted once per image). A scanned page is close to 1.
	ImageCoverage float64
	// TextObjects and InvisibleTextObjects count text objects on the page;
	// invisible text (render mode 3) is how scanners and OCR tools lay a
	// text layer over a page image.
	TextObjects          int
	InvisibleTextObjects int
}

// AnalyzePage returns the text and the image/text make-up of a page (0-based).
func (d *Document) AnalyzePage(index int) (PageAnalysis, error) {
	page, err := d.page(index)
	if err != nil {
		return PageAnalysis{}, err
	}
	var a PageAnalysis
	text, err := d.instance.GetPageText(&requests.GetPageText{Page: page})
	if err != nil {
		return PageAnalysis{}, fmt.Errorf("reading text of page %d: %w", index+1, err)
	}
	a.Text = text.Text

	width, height, err := d.PageSize(index)
	if err != nil {
		return PageAnalysis{}, err
	}
	pageArea := width * height

	count, err := d.instance.FPDFPage_CountObjects(&requests.FPDFPage_CountObjects{Page: page})
	if err != nil {
		return PageAnalysis{}, fmt.Errorf("counting objects of page %d: %w", index+1, err)
	}
	var imageArea float64
	for i := 0; i < count.Count; i++ {
		obj, err := d.instance.FPDFPage_GetObject(&requests.FPDFPage_GetObject{Page: page, Index: i})
		if err != nil {
			continue
		}
		typ, err := d.instance.FPDFPageObj_GetType(&requests.FPDFPageObj_GetType{PageObject: obj.PageObject})
		if err != nil {
			continue
		}
		switch typ.Type {
		case enums.FPDF_PAGEOBJ_IMAGE:
			b, err := d.instance.FPDFPageObj_GetBounds(&requests.FPDFPageObj_GetBounds{PageObject: obj.PageObject})
			if err != nil {
				continue
			}
			w := math.Max(0, math.Min(float64(b.Right), width)-math.Max(float64(b.Left), 0))
			h := math.Max(0, math.Min(float64(b.Top), height)-math.Max(float64(b.Bottom), 0))
			imageArea += w * h
		case enums.FPDF_PAGEOBJ_TEXT:
			a.TextObjects++
			mode, err := d.instance.FPDFTextObj_GetTextRenderMode(&requests.FPDFTextObj_GetTextRenderMode{PageObject: obj.PageObject})
			if err == nil && mode.TextRenderMode == enums.FPDF_TEXTRENDERMODE_INVISIBLE {
				a.InvisibleTextObjects++
			}
		}
	}
	if pageArea > 0 {
		a.ImageCoverage = math.Min(1, imageArea/pageArea)
	}
	return a, nil
}
