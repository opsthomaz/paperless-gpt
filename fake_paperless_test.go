package main

// A stateful fake of the paperless-ngx 3.6 REST API for tests that need the
// server to remember what was written. It models what the client relies on:
//   - PATCH /api/documents/{id}/ with "tags" replaces the tag set, and with
//     "custom_fields" replaces the set of custom field values;
//   - names of tags, correspondents and document types are at most 128
//     characters and unique, case-sensitively;
//   - ?fields= limits a document to the fields asked for;
//   - text fields are stored without surrounding whitespace.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type fakeDoc struct {
	ID            int
	Title         string
	Content       string
	Tags          []int
	Correspondent *int
	DocumentType  *int
	Created       string
	CustomFields  []map[string]interface{}
}

type fakeReq struct {
	Method string
	Path   string
	Query  string
	Body   string
	Accept string
}

type fakePaperless struct {
	t  *testing.T
	mu sync.Mutex

	srv *httptest.Server

	tags           map[int]string
	correspondents map[int]string
	docTypes       map[int]string
	customFields   []map[string]interface{}
	docs           map[int]*fakeDoc
	nextID         int

	reqs []fakeReq

	// onPatch runs before a document PATCH is applied (with the lock held).
	onPatch func(f *fakePaperless, id int, body map[string]interface{})
	// rejectPatch, when it returns true, makes a document PATCH fail with 400.
	rejectPatch func(body map[string]interface{}) bool
}

func newFakePaperless(t *testing.T) *fakePaperless {
	f := &fakePaperless{
		t:              t,
		tags:           map[int]string{},
		correspondents: map[int]string{},
		docTypes:       map[int]string{},
		docs:           map[int]*fakeDoc{},
		nextID:         100,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePaperless) client() *PaperlessClient {
	c := NewPaperlessClient(f.srv.URL, "test-token")
	c.HTTPClient = f.srv.Client()
	c.CacheFolder = f.t.TempDir()
	return c
}

// newHistoryTestDB returns an empty history database of its own.
func newHistoryTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.TempDir()+"/history.db"), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&ModificationHistory{}))
	require.NoError(t, migrateHistoryStore(db))
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return db
}

func (f *fakePaperless) add(m map[int]string, name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	m[f.nextID] = name
	return f.nextID
}

func (f *fakePaperless) addTag(name string) int           { return f.add(f.tags, name) }
func (f *fakePaperless) addCorrespondent(name string) int { return f.add(f.correspondents, name) }
func (f *fakePaperless) addDocType(name string) int       { return f.add(f.docTypes, name) }

func (f *fakePaperless) addDoc(d *fakeDoc) *fakeDoc {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.docs[d.ID] = d
	return d
}

// doc returns a copy of the stored document.
func (f *fakePaperless) doc(id int) fakeDoc {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := *f.docs[id]
	d.Tags = append([]int(nil), d.Tags...)
	return d
}

func (f *fakePaperless) tagNames(ids []int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, id := range ids {
		out = append(out, f.tags[id])
	}
	sort.Strings(out)
	return out
}

func (f *fakePaperless) requests(method, pathPrefix string) []fakeReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeReq
	for _, r := range f.reqs {
		if (method == "" || r.Method == method) && strings.HasPrefix(r.Path, pathPrefix) {
			out = append(out, r)
		}
	}
	return out
}

func writeFakeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakePaperless) docJSON(d *fakeDoc, fields string) map[string]interface{} {
	cfs := d.CustomFields
	if cfs == nil {
		cfs = []map[string]interface{}{}
	}
	tags := d.Tags
	if tags == nil {
		tags = []int{}
	}
	full := map[string]interface{}{
		"id": d.ID, "title": d.Title, "content": d.Content, "tags": tags,
		"correspondent": d.Correspondent, "document_type": d.DocumentType,
		"created": d.Created, "original_file_name": "scan.pdf", "notes": []interface{}{},
		"custom_fields": cfs, "owner": 1,
	}
	if fields == "" {
		return full
	}
	limited := map[string]interface{}{}
	for _, name := range strings.Split(fields, ",") {
		if value, ok := full[name]; ok {
			limited[name] = value
		}
	}
	return limited
}

func (f *fakePaperless) namedList(w http.ResponseWriter, m map[int]string, kind string) {
	ids := make([]int, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	items := []map[string]interface{}{}
	for _, id := range ids {
		count := 0
		for _, d := range f.docs {
			switch kind {
			case "correspondent":
				if d.Correspondent != nil && *d.Correspondent == id {
					count++
				}
			case "document_type":
				if d.DocumentType != nil && *d.DocumentType == id {
					count++
				}
			default:
				for _, t := range d.Tags {
					if t == id {
						count++
					}
				}
			}
		}
		items = append(items, map[string]interface{}{"id": id, "name": m[id], "document_count": count})
	}
	writeFakeJSON(w, 200, map[string]interface{}{"count": len(items), "next": nil, "previous": nil, "results": items})
}

func (f *fakePaperless) createNamed(w http.ResponseWriter, body []byte, m map[int]string) {
	var in map[string]interface{}
	_ = json.Unmarshal(body, &in)
	name, _ := in["name"].(string)
	if strings.TrimSpace(name) == "" {
		writeFakeJSON(w, 400, map[string]interface{}{"name": []string{"This field may not be blank."}})
		return
	}
	if len([]rune(name)) > 128 {
		writeFakeJSON(w, 400, map[string]interface{}{"name": []string{"Ensure this field has no more than 128 characters."}})
		return
	}
	for _, n := range m {
		if n == name {
			writeFakeJSON(w, 400, map[string]interface{}{"error": []string{"Object violates owner / name unique constraint"}})
			return
		}
	}
	f.nextID++
	m[f.nextID] = name
	writeFakeJSON(w, 201, map[string]interface{}{"id": f.nextID, "name": name})
}

func toIntSlice(v interface{}) []int {
	arr, _ := v.([]interface{})
	out := []int{}
	for _, x := range arr {
		if n, ok := x.(float64); ok {
			out = append(out, int(n))
		}
	}
	return out
}

func (f *fakePaperless) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, fakeReq{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Body: string(body), Accept: r.Header.Get("Accept")})

	if r.Header.Get("Authorization") != "Token test-token" {
		writeFakeJSON(w, 401, map[string]string{"detail": "Invalid token."})
		return
	}
	// Like paperless-ngx 3.6: versions 9 and 10 are served, 10 by default.
	if accept := r.Header.Get("Accept"); strings.Contains(accept, "version=") {
		version := strings.TrimSpace(accept[strings.Index(accept, "version=")+len("version="):])
		if version != "9" && version != "10" {
			writeFakeJSON(w, 406, map[string]string{"detail": "Invalid version in \"Accept\" header."})
			return
		}
	}
	w.Header().Set("X-Api-Version", "10")

	p := r.URL.Path
	switch {
	case p == "/api/tags/" && r.Method == "GET":
		f.namedList(w, f.tags, "tag")
	case p == "/api/tags/" && r.Method == "POST":
		f.createNamed(w, body, f.tags)
	case p == "/api/correspondents/" && r.Method == "GET":
		f.namedList(w, f.correspondents, "correspondent")
	case p == "/api/correspondents/" && r.Method == "POST":
		f.createNamed(w, body, f.correspondents)
	case p == "/api/document_types/" && r.Method == "GET":
		f.namedList(w, f.docTypes, "document_type")
	case p == "/api/document_types/" && r.Method == "POST":
		f.createNamed(w, body, f.docTypes)
	case p == "/api/custom_fields/" && r.Method == "GET":
		fields := f.customFields
		if fields == nil {
			fields = []map[string]interface{}{}
		}
		writeFakeJSON(w, 200, map[string]interface{}{"count": len(fields), "next": nil, "previous": nil, "results": fields})
	case strings.HasPrefix(p, "/api/documents/"):
		parts := strings.Split(strings.Trim(strings.TrimPrefix(p, "/api/documents/"), "/"), "/")
		id, _ := strconv.Atoi(parts[0])
		d, ok := f.docs[id]
		if !ok || len(parts) != 1 {
			writeFakeJSON(w, 404, map[string]string{"detail": "Not found."})
			return
		}
		switch r.Method {
		case "GET":
			writeFakeJSON(w, 200, f.docJSON(d, r.URL.Query().Get("fields")))
		case "PATCH":
			var in map[string]interface{}
			if err := json.Unmarshal(body, &in); err != nil {
				writeFakeJSON(w, 400, map[string]string{"detail": "bad json"})
				return
			}
			if f.onPatch != nil {
				f.onPatch(f, id, in)
			}
			if f.rejectPatch != nil && f.rejectPatch(in) {
				writeFakeJSON(w, 400, map[string]interface{}{"detail": "rejected"})
				return
			}
			if v, ok := in["title"].(string); ok {
				if len([]rune(v)) > 128 {
					writeFakeJSON(w, 400, map[string]interface{}{"title": []string{"Ensure this field has no more than 128 characters."}})
					return
				}
				if strings.TrimSpace(v) == "" {
					writeFakeJSON(w, 400, map[string]interface{}{"title": []string{"This field may not be blank."}})
					return
				}
				d.Title = strings.TrimSpace(v)
			}
			if v, ok := in["content"].(string); ok {
				d.Content = strings.TrimSpace(v)
			}
			if v, ok := in["created"].(string); ok {
				d.Created = v
			}
			if v, ok := in["tags"]; ok {
				d.Tags = toIntSlice(v)
			}
			for key, target := range map[string]**int{"correspondent": &d.Correspondent, "document_type": &d.DocumentType} {
				v, present := in[key]
				if !present {
					continue
				}
				if n, ok := v.(float64); ok {
					id := int(n)
					*target = &id
				} else {
					*target = nil
				}
			}
			if v, ok := in["custom_fields"]; ok {
				arr, _ := v.([]interface{})
				d.CustomFields = []map[string]interface{}{}
				for _, x := range arr {
					m, _ := x.(map[string]interface{})
					d.CustomFields = append(d.CustomFields, map[string]interface{}{"field": m["field"], "value": m["value"]})
				}
			}
			writeFakeJSON(w, 200, f.docJSON(d, ""))
		default:
			w.WriteHeader(405)
		}
	default:
		f.t.Errorf("fakePaperless: unexpected request %s %s", r.Method, r.URL.String())
		writeFakeJSON(w, 404, map[string]string{"detail": "no route " + p})
	}
}

// historyEnv is a fake paperless-ngx, a client for it and a history
// database of its own.
type historyEnv struct {
	fake   *fakePaperless
	client *PaperlessClient
	db     *gorm.DB
}

func newHistoryEnv(t *testing.T) *historyEnv {
	t.Helper()
	fake := newFakePaperless(t)
	return &historyEnv{fake: fake, client: fake.client(), db: newHistoryTestDB(t)}
}
