package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	testTag = "dngjzjnxkvlwkeua"
	// errText is what ClickHouse appends to a response that fails half way.
	errText = "Code: 241. DB::Exception: Memory limit (total) exceeded. (MEMORY_LIMIT_EXCEEDED) (version 24.3.1.1 (official build))"
)

func taggedBlock(tag string) string {
	return "\r\n__exception__\r\n" + tag + "\r\n" + errText + "\n" + "121 " + tag + "\r\n__exception__\r\n"
}

func TestBodyEndCheck(t *testing.T) {
	const (
		ok = iota
		exception
		unverified
		otherError
	)
	cases := []struct {
		name    string
		format  string
		body    string
		tag     string
		header  map[string]string
		waited  bool
		readErr error
		want    int
	}{
		{name: "complete TSV", format: "TSV", body: "1\ta\n2\tb\n", want: ok},
		{name: "empty body", format: "TSV", want: ok},

		{name: "tagged TSV", format: "TSV", body: "1\n" + taggedBlock(testTag), tag: testTag, want: exception},
		{name: "tagged Native", format: "Native", body: "\x01\x02\x00" + taggedBlock(testTag), tag: testTag, want: exception},
		{name: "tagged JSONEachRow, HTTP body cut", format: "JSONEachRow", body: `{"a":1}` + taggedBlock(testTag), tag: testTag, readErr: io.ErrUnexpectedEOF, want: exception},
		{name: "block with the tag of another response is data", format: "TSV", body: "1\n" + taggedBlock("aaaabbbbccccdddd"), tag: testTag, want: ok},
		{name: "error text as data, tagged server", format: "TSV", body: errText + "\n", tag: testTag, want: ok},

		{name: "plain text after JSON rows", format: "JSONEachRow", body: "{\"a\":1}\n" + errText + "\n", want: exception},
		{name: "plain text after CSV rows", format: "CSV", body: "1,\"a\"\n" + errText + "\n", want: exception},
		{name: "plain text inside a cut CSV value", format: "CSV", body: "1,\"ab" + errText + "\n", want: exception},
		{name: "error text inside a CSV value", format: "CSV", body: "1,\"" + errText + "\"\n", want: ok},
		{name: "error text inside a JSON value", format: "JSONEachRow", body: `{"message":"` + errText + "\"}\n", want: ok},

		{name: "plain text after TSV rows", format: "TSV", body: "1\n" + errText + "\n", want: unverified},
		{name: "plain text after Native blocks", format: "Native", body: "\x01\x02\x00" + errText + "\n", want: unverified},
		{name: "same, after wait_end_of_query", format: "TSV", body: "1\n" + errText + "\n", waited: true, want: ok},

		{name: "exception row", format: "JSONEachRow", body: "{\"a\":1}\n{\"exception\":\"" + errText + "\"}\n", want: exception},
		{name: "exception row, tagged server", format: "JSONEachRow", body: "{\"a\":1}\n{\"exception\":\"" + errText + "\"}\n", tag: testTag, want: exception},
		{name: "column named exception", format: "JSONEachRow", body: "{\"exception\":\"\"}\n{\"exception\":\"" + errText + "\"}\n", want: ok},
		{name: "only a column named exception", format: "JSONEachRow", body: "{\"exception\":\"" + errText + "\"}\n", want: ok},

		{name: "Parquet with footer", format: "Parquet", body: "PAR1dataPAR1", want: ok},
		{name: "Parquet without footer", format: "Parquet", body: "PAR1data", want: otherError},
		{name: "Parquet with error text", format: "Parquet", body: "PAR1data" + errText + "\n", want: exception},

		{name: "exception code header on a 200", format: "TSV", body: "1\n", header: map[string]string{"X-ClickHouse-Exception-Code": "241"}, want: exception},
		{name: "the server's format wins", format: "JSON", header: map[string]string{"X-ClickHouse-Format": "TabSeparated"}, body: errText + "\n", want: unverified},
		{name: "cut body", format: "TSV", body: "1\n", readErr: io.ErrUnexpectedEOF, want: otherError},
		{name: "cut body with marker", format: "TSV", body: "1\n__exception__\r\n" + errText, readErr: io.ErrUnexpectedEOF, want: exception},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for k, v := range tc.header {
				h.Set(k, v)
			}
			if tc.tag != "" {
				h.Set("X-ClickHouse-Exception-Tag", tc.tag)
			}
			err := bodyEnd{
				header: h, format: tc.format, tail: []byte(tc.body), size: int64(len(tc.body)),
				waited: tc.waited, readErr: tc.readErr, queryID: "qid",
			}.check()
			var chx *CHException
			got := otherError
			switch {
			case err == nil:
				got = ok
			case errors.Is(err, ErrUnverifiedEnd):
				got = unverified
			case errors.As(err, &chx):
				got = exception
			}
			if got != tc.want {
				t.Fatalf("got outcome %d (%v), want %d", got, err, tc.want)
			}
			if got == exception && chx.Code != 241 {
				t.Errorf("code = %d, want 241", chx.Code)
			}
			if got == exception && strings.Contains(tc.body, errText) {
				if chx.Message != errText || chx.Name != "MEMORY_LIMIT_EXCEEDED" {
					t.Errorf("message = %q, name = %q", chx.Message, chx.Name)
				}
			}
		})
	}
}

// The tail is kept across many writes, and only its end matters.
func TestTailWriter(t *testing.T) {
	w := &tailWriter{}
	var all bytes.Buffer
	for i := range 5000 {
		chunk := bytes.Repeat([]byte{byte('a' + i%26)}, 97)
		all.Write(chunk)
		_, _ = w.Write(chunk)
	}
	if w.n != int64(all.Len()) {
		t.Errorf("size = %d, want %d", w.n, all.Len())
	}
	if !bytes.Equal(tailOf(w.buf), tailOf(all.Bytes())) {
		t.Error("the tail is not the end of what was written")
	}
}

func TestStream_TaggedExceptionIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("http_write_exception_in_output_format"); got != "0" {
			t.Errorf("http_write_exception_in_output_format = %q, want 0", got)
		}
		w.Header().Set("X-ClickHouse-Exception-Tag", testTag)
		_, _ = io.WriteString(w, strings.Repeat("row\n", 100000)+taggedBlock(testTag))
	}))
	defer srv.Close()

	_, err := newTestSQLClient(t, srv).Stream(context.Background(), "SELECT 1", SQLOptions{Format: "Native"}, io.Discard)
	var chx *CHException
	if !errors.As(err, &chx) || chx.Code != 241 {
		t.Fatalf("want CHException 241, got %v", err)
	}
}

// A server that breaks the chunked body on purpose: no final chunk.
func TestStream_BrokenChunkedBodyIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "1\n")
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer srv.Close()

	c := newTestSQLClient(t, srv)
	if _, err := c.Stream(context.Background(), "SELECT 1", SQLOptions{Format: "TSV"}, io.Discard); err == nil {
		t.Error("Stream: want an error for a cut body")
	}
	res, err := c.Query(context.Background(), "SELECT 1", SQLOptions{Format: "TSV"})
	if err == nil {
		t.Fatal("Query: want an error for a cut body")
	}
	if res == nil || string(res.Body) != "1\n" {
		t.Errorf("Query should return what was received, got %+v", res)
	}
}

// An old server cannot say whether the last row is an error, so the read is
// repeated with wait_end_of_query=1, where the HTTP status decides.
func TestQuery_UnverifiedEndIsRepeated(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fails bool
	}{{"it was data", false}, {"it was an error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var hits int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&hits, 1)
				if r.URL.Query().Get("wait_end_of_query") == "1" && tc.fails {
					w.Header().Set("X-ClickHouse-Exception-Code", "241")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, errText)
					return
				}
				_, _ = io.WriteString(w, "x\n"+errText+"\n")
			}))
			defer srv.Close()

			res, err := newTestSQLClient(t, srv).Query(context.Background(), "SELECT exception FROM log", SQLOptions{Format: "TSV"})
			if hits != 2 {
				t.Errorf("%d requests, want 2", hits)
			}
			var chx *CHException
			if tc.fails && (!errors.As(err, &chx) || chx.Code != 241) {
				t.Errorf("want CHException 241, got %v", err)
			}
			if !tc.fails && (err != nil || !strings.HasPrefix(string(res.Body), "x\n")) {
				t.Errorf("want the rows, got %v, %v", res, err)
			}
		})
	}
}

// A write is never repeated: it asks for a definite status the first time.
func TestQuery_WriteWaitsForTheEnd(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.URL.Query().Get("wait_end_of_query") != "1" {
			t.Error("a write must be sent with wait_end_of_query=1")
		}
		_, _ = io.WriteString(w, errText+"\n")
	}))
	defer srv.Close()

	if _, err := newTestSQLClient(t, srv).Query(context.Background(), "INSERT ...", SQLOptions{Format: "TSV", Write: true}); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if hits != 1 {
		t.Errorf("%d requests, want 1", hits)
	}
}

func TestCountRows(t *testing.T) {
	cases := []struct {
		format, body string
		summary      int64
		want         int64
	}{
		{"JSON", `{"data":[{"a":1},{"a":2}],"rows":2}`, 0, 2},
		{"JSONCompact", `{"data":[[1]],"rows":1}`, 0, 1},
		{"JSONEachRow", "{\"a\":1}\n{\"a\":2}\n", 0, 2},
		{"JSONEachRow", "{\"a\":1}\n{\"a\":2}", 0, 2},
		{"JSONCompactEachRowWithNamesAndTypes", "[\"a\"]\n[\"Int8\"]\n[1]\n", 0, 1},
		{"TabSeparated", "1\n2\n3\n", 0, 3},
		{"TSVWithNames", "a\n1\n", 0, 1},
		{"CSV", "1,\"two\nlines\"\n2,\"say \"\"hi\"\"\"\n", 0, 2},
		{"CSVWithNames", "\"a\"\n1\n", 0, 1},
		{"Vertical", "Row 1:\n", 7, 7},
		{"Vertical", "Row 1:\n", 0, -1},
		{"TSV", "", 0, 0},
	}
	for _, tc := range cases {
		if got := countRows([]byte(tc.body), tc.format, CHSummary{ResultRows: tc.summary}); got != tc.want {
			t.Errorf("countRows(%q, %s) = %d, want %d", tc.body, tc.format, got, tc.want)
		}
	}
}

func TestLimitReached(t *testing.T) {
	cases := []struct {
		rows  int64
		limit int
		want  bool
	}{{999, 1000, false}, {1000, 1000, true}, {1200, 1000, true}, {5000, 0, false}, {-1, 1000, false}}
	for _, tc := range cases {
		if got := (&SQLResult{Rows: tc.rows, Limit: tc.limit}).LimitReached(); got != tc.want {
			t.Errorf("rows %d, limit %d: got %v, want %v", tc.rows, tc.limit, got, tc.want)
		}
	}
}

// JSONColumns has the columns at the top level, so system.query_log.exception
// looks like the field of the JSON envelope, except that it is an array.
func TestExceptionFromBody_JSONColumns(t *testing.T) {
	if chx := exceptionFromBody([]byte(`{"exception": ["`+errText+`", ""]}`), "JSONColumns", "qid"); chx != nil {
		t.Errorf("a column named exception was read as an error: %v", chx)
	}
	chx := exceptionFromBody([]byte(`{"a": [1], "exception": "`+errText+`"}`), "JSONColumns", "qid")
	if chx == nil || chx.Code != 241 {
		t.Errorf("want CHException 241, got %v", chx)
	}
}
