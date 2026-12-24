// Detection of ClickHouse errors that arrive after the server has already
// answered HTTP 200.
//
// chx sends http_write_exception_in_output_format=0, so an error never looks
// like a row of data. What the end of a failed body looks like then depends on
// the server version:
//
//	with an X-ClickHouse-Exception-Tag header (current servers, all formats):
//	    \r\n__exception__\r\n<TAG>\r\n<message>\n<length> <TAG>\r\n__exception__\r\n
//	    TAG is random for each response, so data cannot be mistaken for it.
//	without the header, newer: "__exception__\r\n<message>" and an HTTP body that
//	    is cut on purpose, which Go reports as "unexpected EOF".
//	without the header, older: "Code: NNN. DB::Exception: ... (version X)\n" is
//	    appended and the HTTP body ends normally. A text row can hold the same
//	    characters (system.query_log does), so in some formats only the server
//	    can tell: the query is sent again with wait_end_of_query=1, which gives
//	    a real HTTP error status.
package client

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

const (
	exceptionMarker = "__exception__"
	// tailSize is how much of the end of a stream is kept for inspection. The
	// tagged block is at most 16 KiB.
	tailSize = 64 * 1024
)

// ErrUnverifiedEnd means that a stream ended with text that is either a
// ClickHouse error or a row holding the same text. Discard the output and send
// the query again with SQLOptions.WaitEndOfQuery to find out.
var ErrUnverifiedEnd = errors.New("the response ends with ClickHouse error text and the server does not say whether it is data")

// plainException matches an error message that runs up to the end of the body.
var plainException = regexp.MustCompile(`(?s)Code: \d+\. DB::Exception: .*\(version [^\n]*\)\s*$`)

// exceptionValue matches a whole value that is an error message.
var exceptionValue = regexp.MustCompile(`(?s)^Code: \d+\. DB::Exception: .*\(version .*\)\s*$`)

// bodyEnd is what is known about a 2xx response once its body has been read.
type bodyEnd struct {
	header  http.Header
	format  string // requested format; the X-ClickHouse-Format header wins
	tail    []byte // last bytes of the body
	size    int64  // length of the whole body
	waited  bool   // the query was sent with wait_end_of_query=1
	readErr error  // error while reading the body
	queryID string
}

// check returns nil when the body is complete, a *CHException when the server
// reported an error inside it, ErrUnverifiedEnd when that cannot be told, or
// the read error.
func (e bodyEnd) check() error {
	if msg, ok := taggedException(e.tail, e.header.Get("X-ClickHouse-Exception-Tag")); ok {
		return newCHException(msg, e.queryID)
	}
	// Older servers can still set the code when only a part of the headers was sent.
	if chx := exceptionFromHeaders(e.header, e.queryID); chx != nil && chx.Code != 0 {
		chx.Message = "the query failed after the response had started"
		if loc := plainException.FindIndex(e.tail); loc != nil {
			chx.Message = strings.TrimSpace(string(e.tail[loc[0]:]))
			chx.Name = parseExceptionName(chx.Message)
		}
		return chx
	}

	plain := ""
	if loc := plainException.FindIndex(e.tail); loc != nil {
		plain = strings.TrimSpace(string(e.tail[loc[0]:]))
	}
	if e.readErr != nil {
		if plain != "" {
			return newCHException(plain, e.queryID)
		}
		return fmt.Errorf("response cut before its end: %w", e.readErr)
	}

	format := e.header.Get("X-ClickHouse-Format")
	if format == "" {
		format = e.format
	}
	if msg, ok := exceptionRow(e.tail, format); ok {
		return newCHException(msg, e.queryID)
	}
	if format == "Parquet" && e.size > 0 && !bytes.HasSuffix(e.tail, []byte("PAR1")) {
		if plain != "" {
			return newCHException(plain, e.queryID)
		}
		return errors.New("incomplete Parquet data: the footer is missing")
	}
	if plain == "" || e.header.Get("X-ClickHouse-Exception-Tag") != "" {
		return nil
	}
	// JSON and CSV quote strings, so no row can end like a bare message.
	if strings.HasPrefix(format, "JSON") || strings.HasPrefix(format, "CSV") {
		return newCHException(plain, e.queryID)
	}
	if e.waited {
		// The server had finished the query before it answered 200: it is data.
		return nil
	}
	return ErrUnverifiedEnd
}

// taggedException extracts the message from the block that is marked with the
// tag of this response.
func taggedException(tail []byte, tag string) (string, bool) {
	if tag == "" {
		return "", false
	}
	start := []byte(exceptionMarker + "\r\n" + tag + "\r\n")
	i := bytes.LastIndex(tail, start)
	if i < 0 {
		return "", false
	}
	msg := tail[i+len(start):]
	if j := bytes.LastIndex(msg, []byte(" "+tag)); j >= 0 {
		msg = msg[:j]
		// Drop the "<message_length>" that precedes the closing tag.
		if k := bytes.LastIndexByte(msg, '\n'); k >= 0 {
			msg = msg[:k]
		}
	}
	return strings.TrimSpace(string(msg)), true
}

// exceptionRow finds the {"exception": "Code: ..."} line that a server writes
// when the setting is forced to 1, for example by a SETTINGS clause in the SQL.
// It counts only when the row before it has no such key: otherwise "exception"
// is a column of the result.
func exceptionRow(tail []byte, format string) (string, bool) {
	switch format {
	case "JSONEachRow", "JSONStringsEachRow", "JSONLines", "NDJSON":
	default:
		return "", false
	}
	lines := bytes.Split(bytes.TrimSpace(tail), []byte("\n"))
	if len(lines) < 2 {
		return "", false
	}
	last, prev := lines[len(lines)-1], lines[len(lines)-2]
	if !gjson.ValidBytes(last) || !gjson.ValidBytes(prev) || gjson.GetBytes(prev, "exception").Exists() {
		return "", false
	}
	row := gjson.ParseBytes(last).Map()
	msg := row["exception"].String()
	if len(row) != 1 || !exceptionValue.MatchString(msg) {
		return "", false
	}
	return msg, true
}

func newCHException(msg, queryID string) *CHException {
	return &CHException{
		Code:    parseExceptionCode(msg),
		Name:    parseExceptionName(msg),
		Message: msg,
		QueryID: queryID,
	}
}

// tailWriter keeps the last tailSize bytes written to it.
type tailWriter struct {
	buf []byte
	n   int64
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.n += int64(len(p))
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*tailSize {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-tailSize:]...)
	}
	return len(p), nil
}

// tailOf returns the last tailSize bytes of b.
func tailOf(b []byte) []byte {
	if len(b) > tailSize {
		return b[len(b)-tailSize:]
	}
	return b
}

// countRows returns the number of rows in a complete body, or -1 when the
// format does not let chx count them.
func countRows(body []byte, format string, summary CHSummary) int64 {
	switch format {
	case "JSON", "JSONStrings", "JSONCompact", "JSONCompactStrings", "JSONColumnsWithMetadata":
		if r := gjson.GetBytes(body, "rows"); r.Exists() {
			return r.Int()
		}
		return -1
	}
	lines := int64(0)
	switch {
	case strings.HasPrefix(format, "JSON") && strings.Contains(format, "EachRow"), format == "JSONLines", format == "NDJSON",
		strings.HasPrefix(format, "TSV"), strings.HasPrefix(format, "TabSeparated"):
		lines = int64(bytes.Count(body, []byte("\n")))
		if len(body) > 0 && body[len(body)-1] != '\n' {
			lines++
		}
	case strings.HasPrefix(format, "CSV"):
		// A quoted value may contain line breaks. An escaped quote is doubled, so
		// it leaves the state as it was.
		quoted := false
		for _, b := range body {
			switch {
			case b == '"':
				quoted = !quoted
			case b == '\n' && !quoted:
				lines++
			}
		}
	default:
		if summary.ResultRows > 0 {
			return summary.ResultRows
		}
		return -1
	}
	if strings.Contains(format, "WithNames") {
		lines--
	}
	if strings.Contains(format, "AndTypes") {
		lines--
	}
	return max(lines, 0)
}

// codeFromHeader returns the ClickHouse error code of a response, 0 if absent.
func codeFromHeader(h http.Header) int {
	code, err := strconv.Atoi(h.Get("X-ClickHouse-Exception-Code"))
	if err != nil {
		return 0
	}
	return code
}
