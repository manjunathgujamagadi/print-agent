package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeSetup gives the wizard a computer with one USB printer, a mailbox that
// takes the password "good", and records what would be installed.
func fakeSetup(t *testing.T) (*setupWizard, *[]*Config) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	var installed []*Config
	saved := []any{setupListPrinters, setupCheckMailbox, setupReachable, setupFinish}
	setupListPrinters = func() ([]printerInfo, error) { return []printerInfo{{Name: "HP LaserJet", Connection: "USB"}}, nil }
	setupCheckMailbox = func(c *Config) (uint32, error) {
		if c.Password != "good" {
			return 0, errors.New("login failed: invalid credentials")
		}
		return 3, nil
	}
	setupReachable = func(ip string) error {
		if ip == "192.168.0.139" {
			return nil
		}
		return errors.New("timeout")
	}
	setupFinish = func(c *Config) error {
		installed = append(installed, c)
		return saveConfig(c)
	}
	t.Cleanup(func() {
		setupListPrinters = saved[0].(func() ([]printerInfo, error))
		setupCheckMailbox = saved[1].(func(*Config) (uint32, error))
		setupReachable = saved[2].(func(string) error)
		setupFinish = saved[3].(func(*Config) error)
	})
	return &setupWizard{token: "tok", done: make(chan struct{})}, &installed
}

func call(w *setupWizard, method, path, token, body string) (int, map[string]any) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("X-Setup-Token", token)
	}
	rec := httptest.NewRecorder()
	w.handler().ServeHTTP(rec, r)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestSetupNeedsTheToken(t *testing.T) {
	w, _ := fakeSetup(t)
	if code, _ := call(w, "GET", "/api/setup/state", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := call(w, "GET", "/api/setup/state", "wrong", ""); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	if code, _ := call(w, "GET", "/?t=wrong", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("page with wrong token: %d", code)
	}
	if code, _ := call(w, "GET", "/?t=tok", "", ""); code != http.StatusOK {
		t.Fatalf("page: %d", code)
	}
}

func TestSetupListsPrinters(t *testing.T) {
	w, _ := fakeSetup(t)
	code, out := call(w, "GET", "/api/setup/state", "tok", "")
	if code != 200 || !strings.Contains(toJSON(out["printers"]), "HP LaserJet") {
		t.Fatalf("%d %v", code, out)
	}
}

func TestSetupChecksThePrinter(t *testing.T) {
	w, _ := fakeSetup(t)
	cases := []struct {
		body, want string
	}{
		{`{"printer":"HP LaserJet"}`, ""},
		{`{"printerIp":"192.168.0.139"}`, ""},
		{`{}`, "choose your printer"},
		{`{"printer":"Old printer"}`, "isn't on this computer"},
		{`{"printerIp":"192.168.0.193"}`, "same Wi-Fi"},
		{`{"printerIp":"printer"}`, "isn't an IP address"},
	}
	for _, c := range cases {
		code, out := call(w, "POST", "/api/setup/check-printer", "tok", c.body)
		got, _ := out["error"].(string)
		if (c.want == "" && code != 200) || (c.want != "" && !strings.Contains(got, c.want)) {
			t.Errorf("%s: %d %q", c.body, code, got)
		}
	}
}

func TestSetupInstallsAndKeepsTheSavedPassword(t *testing.T) {
	w, installed := fakeSetup(t)
	if _, out := call(w, "POST", "/api/setup/check-mailbox", "tok", `{"email":"shop@gmail.com","password":"bad"}`); !strings.Contains(out["error"].(string), "app password is wrong") {
		t.Fatalf("bad password: %v", out)
	}
	code, out := call(w, "POST", "/api/setup/install", "tok", `{"printer":"HP LaserJet","email":"shop@gmail.com","password":"good","allowedSenders":"A@x.com, b@y.com"}`)
	if code != 200 || out["email"] != "shop@gmail.com" {
		t.Fatalf("%d %v", code, out)
	}
	c := (*installed)[0]
	if c.IMAPHost != "imap.gmail.com" || c.PrinterName != "HP LaserJet" || strings.Join(c.AllowedSenders, ",") != "a@x.com,b@y.com" || c.StatusKey == "" {
		t.Fatalf("installed %+v", c)
	}

	// Opened again to change the printer: the password field is left empty.
	code, out = call(w, "POST", "/api/setup/install", "tok", `{"printerIp":"192.168.0.139","email":"shop@gmail.com"}`)
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if c := (*installed)[1]; c.Password != "good" || c.PrinterIP != "192.168.0.139" || c.StatusKey != (*installed)[0].StatusKey {
		t.Fatalf("re-installed %+v", c)
	}

	// Another mailbox needs its own password.
	if _, out := call(w, "POST", "/api/setup/install", "tok", `{"printer":"HP LaserJet","email":"other@gmail.com"}`); !strings.Contains(out["error"].(string), "app password") {
		t.Fatalf("other mailbox: %v", out)
	}
}

func TestSetupCloses(t *testing.T) {
	w, _ := fakeSetup(t)
	call(w, "POST", "/api/setup/close", "tok", `{}`)
	call(w, "POST", "/api/setup/close", "tok", `{}`) // twice is fine
	select {
	case <-w.done:
	default:
		t.Fatal("not closed")
	}
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestWatchesTheChosenFolder(t *testing.T) {
	inbox := &Config{Email: "Shop@Gmail.com", Folder: "INBOX"}
	sales := &Config{Email: "Shop@Gmail.com", Folder: "sales"}
	// Settings saved by older versions have no folder: they keep watching the Inbox.
	if mailFolder(&Config{}) != "INBOX" || mailFolder(inbox) != "INBOX" || mailFolder(&Config{Folder: "inbox"}) != "INBOX" || mailFolder(sales) != "sales" {
		t.Fatal("folder")
	}
	// Each folder numbers its emails separately, so each has its own place in state.json;
	// the inbox keeps the key older versions used.
	if stateKey(inbox) != "shop@gmail.com" || stateKey(&Config{Email: "shop@gmail.com"}) != "shop@gmail.com" || stateKey(sales) != "shop@gmail.com#sales" {
		t.Fatalf("keys %q %q", stateKey(inbox), stateKey(sales))
	}
	// What is typed in setup: empty means the sales label, inbox the Inbox, anything else that label.
	for typed, want := range map[string]string{"": "sales", "  ": "sales", "inbox": "INBOX", "INBOX": "INBOX", " Orders ": "Orders", "Sales/2026": "Sales/2026"} {
		if got := normalizeFolder(typed); got != want {
			t.Errorf("normalizeFolder(%q) = %q, want %q", typed, got, want)
		}
	}

	w, installed := fakeSetup(t)
	cases := []struct{ folder, saved string }{
		{``, "sales"},
		{`"folder":" sales ",`, "sales"},
		{`"folder":"inbox",`, "INBOX"},
		{`"folder":"orders",`, "orders"},
	}
	for i, c := range cases {
		code, out := call(w, "POST", "/api/setup/install", "tok", `{`+c.folder+`"printer":"HP LaserJet","email":"shop@gmail.com","password":"good"}`)
		if code != 200 || out["folder"] != c.saved || (*installed)[i].Folder != c.saved {
			t.Fatalf("%s: %d %v %+v", c.folder, code, out, (*installed)[i])
		}
	}
	// Opened again: the saved folder is shown.
	if _, out := call(w, "GET", "/api/setup/state", "tok", ""); !strings.Contains(toJSON(out["current"]), `"folder":"orders"`) {
		t.Fatalf("state: %v", out["current"])
	}
}
