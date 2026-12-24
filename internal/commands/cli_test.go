package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"
)

const midStreamError = "Code: 241. DB::Exception: Memory limit exceeded. (MEMORY_LIMIT_EXCEEDED) (version 24.3.1.1)"

// runCLI runs chx against srv with a temporary HOME and dummy credentials.
func runCLI(t *testing.T, srv *httptest.Server, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "CHX_") {
			t.Setenv(name, "")
		}
	}
	if srv != nil {
		u, perr := url.Parse(srv.URL)
		if perr != nil {
			t.Fatal(perr)
		}
		// Plain HTTP can only be set in the config file.
		dir := filepath.Join(os.Getenv("HOME"), ".config", "chx")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := fmt.Sprintf("default_profile = \"test\"\n[profiles.test]\nhost = %q\nport = %s\nsecure = false\nsql_user = \"u\"\nsql_password = \"p\"\n", u.Hostname(), u.Port())
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cmd, _, _ := rootCmd.Find(args)
	reset := func(f *pflag.Flag) { _ = f.Value.Set(f.DefValue); f.Changed = false }
	rootCmd.PersistentFlags().VisitAll(reset)
	cmd.Flags().VisitAll(reset)

	oldOut, oldErr := os.Stdout, os.Stderr
	outFile, _ := os.Create(filepath.Join(t.TempDir(), "out"))
	errFile, _ := os.Create(filepath.Join(t.TempDir(), "err"))
	os.Stdout, os.Stderr = outFile, errFile
	rootCmd.SetArgs(args)
	err = Execute()
	os.Stdout, os.Stderr = oldOut, oldErr
	o, _ := os.ReadFile(outFile.Name())
	e, _ := os.ReadFile(errFile.Name())
	return string(o), string(e), err
}

// dumpServer answers for a database with one table; data serves its rows.
func dumpServer(t *testing.T, data http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sql, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(sql), "FROM system.tables"):
			_, _ = io.WriteString(w, `{"data":[{"database":"db","name":"t","engine":"MergeTree","total_rows":"1000"}],"rows":1}`)
		case strings.HasPrefix(string(sql), "SHOW CREATE"):
			_, _ = io.WriteString(w, "CREATE TABLE db.t (a String) ENGINE = MergeTree")
		default:
			data(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDump_MidStreamErrorLeavesNoCompleteTable(t *testing.T) {
	const tag = "dngjzjnxkvlwkeua"
	bodies := map[string]http.HandlerFunc{
		"JSONEachRow": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "{\"a\":\"1\"}\n{\"a\":\"2\"}\n{\"exception\":\""+midStreamError+"\"}\n")
		},
		"Native": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-ClickHouse-Exception-Tag", tag)
			_, _ = io.WriteString(w, "\x01\x02\r\n__exception__\r\n"+tag+"\r\n"+midStreamError+"\n95 "+tag+"\r\n__exception__\r\n")
		},
		"TSV": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("wait_end_of_query") == "1" {
				w.Header().Set("X-ClickHouse-Exception-Code", "241")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, midStreamError)
				return
			}
			_, _ = io.WriteString(w, "1\n2\n"+midStreamError+"\n")
		},
	}
	for format, handler := range bodies {
		for _, compress := range []string{"none", "gzip"} {
			t.Run(format+" "+compress, func(t *testing.T) {
				out := t.TempDir()
				_, _, err := runCLI(t, dumpServer(t, handler), "dump", "--db", "db", "--format", format, "--compress", compress, "--output", out)
				if err == nil || !strings.Contains(err.Error(), "MEMORY_LIMIT_EXCEEDED") {
					t.Errorf("want the ClickHouse error, got %v", err)
				}
				if _, serr := os.Stat(filepath.Join(out, "manifest.json")); serr == nil {
					t.Error("a manifest was written for a failed dump")
				}
				files, _ := filepath.Glob(filepath.Join(out, "db", "*"))
				if len(files) != 1 || !strings.HasSuffix(files[0], "t.sql") {
					t.Errorf("only the DDL should remain, got %v", files)
				}
			})
		}
	}
}

func TestDump_RowThatReadsLikeAnErrorIsKept(t *testing.T) {
	rows := "1\n" + midStreamError + "\n"
	srv := dumpServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, rows) })
	out := t.TempDir()
	if _, _, err := runCLI(t, srv, "dump", "--db", "db", "--format", "TSV", "--output", out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(out, "db", "t.tsv"))
	if err != nil || string(got) != rows {
		t.Errorf("data file = %q (%v), want %q", got, err, rows)
	}
	var mf manifest
	raw, _ := os.ReadFile(filepath.Join(out, "manifest.json"))
	if err := json.Unmarshal(raw, &mf); err != nil || len(mf.Tables) != 1 || mf.Tables[0].Bytes != int64(len(rows)) {
		t.Errorf("manifest = %s (%v)", raw, err)
	}
}

func TestSQL_MidStreamErrorPrintsRowsAndFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "{\"a\":1}\n"+midStreamError+"\n")
	}))
	defer srv.Close()
	stdout, _, err := runCLI(t, srv, "sql", "SELECT a FROM t", "--ndjson")
	if err == nil {
		t.Error("want an error")
	}
	if !strings.HasPrefix(stdout, "{\"a\":1}\n") {
		t.Errorf("the rows received should be printed, got %q", stdout)
	}
}

func TestRowCapNote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"data":[{"name":"a"},{"name":"b"}],"rows":2}`)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"sql", "SELECT 1", "--limit", "2"}, true},
		{[]string{"tables", "list", "--limit", "2"}, true},
		{[]string{"sql", "SELECT 1", "--limit", "3"}, false},
		{[]string{"sql", "SELECT 1", "--limit", "0"}, false},
	} {
		stdout, stderr, err := runCLI(t, srv, tc.args...)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if got := strings.Contains(stderr, "cap of 2 rows"); got != tc.want {
			t.Errorf("%v: stderr = %q, want a note: %v", tc.args, stderr, tc.want)
		}
		if !json.Valid([]byte(stdout)) {
			t.Errorf("%v: stdout is not JSON: %q", tc.args, stdout)
		}
	}
}

func TestUnknownSubcommandFails(t *testing.T) {
	stdout, _, err := runCLI(t, nil, "tables", "lst")
	if err == nil || !strings.Contains(err.Error(), `unknown command "lst"`) {
		t.Errorf("want an unknown command error, got %v", err)
	}
	if stdout != "" {
		t.Errorf("stdout should be empty, got %q", stdout)
	}
}
