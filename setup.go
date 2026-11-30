package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// The setup wizard: the same setup as "print-agent install", as a page in the
// browser, for people who don't use a terminal. On Windows it opens when
// print-agent.exe (or PrintAgentSetup.exe) is double-clicked; anywhere it opens
// with "print-agent setup".
//
// The page is served on 127.0.0.1 only, on a random port, and every API call
// must carry the random token from the page's link, so no other website or
// computer can drive it.

// Swapped out in tests so they don't need a mailbox, a printer or a service.
var (
	setupListPrinters = listPrinters
	setupCheckMailbox = checkMailbox
	setupReachable    = printerReachable
	setupAddPrinter   = setupPrinter
	setupFinish       = finishSetup
	setupTestPage     = sendTestPage
)

// How long the wizard waits with nobody using it before it closes itself.
const setupIdleLimit = 60 * time.Minute

func cmdSetup() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	token := randomToken()
	done := make(chan struct{})
	w := &setupWizard{token: token, done: done, lastUse: time.Now()}
	srv := &http.Server{Handler: w.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()

	link := fmt.Sprintf("http://%s/?t=%s", ln.Addr(), token)
	fmt.Println("Print Agent setup")
	fmt.Println()
	fmt.Println("The setup page is opening in your web browser.")
	fmt.Println("If it doesn't open, copy this link into the browser:")
	fmt.Println("  " + link)
	fmt.Println()
	fmt.Println("Keep this window open until the setup page says \"All set\".")
	if err := openBrowser(link); err != nil {
		fmt.Println("(Couldn't open the browser by itself:", err, ")")
	}

	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-done:
			time.Sleep(500 * time.Millisecond) // let the last answer reach the page
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
			return nil
		case <-tick.C:
			if w.idleFor() > setupIdleLimit {
				fmt.Println("Setup closed after an hour without use. Open it again to continue.")
				return nil
			}
		}
	}
}

func randomToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type setupWizard struct {
	token string
	done  chan struct{}
	once  sync.Once

	mu      sync.Mutex
	lastUse time.Time
}

func (w *setupWizard) idleFor() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Since(w.lastUse)
}

func (w *setupWizard) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(rw http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("t")), []byte(w.token)) != 1 {
			http.Error(rw, "Open the setup link shown in the Print Agent window.", http.StatusUnauthorized)
			return
		}
		serveWeb(rw, "web/setup.html", "text/html; charset=utf-8")
	})
	api := func(path string, h func(r *http.Request) (any, error)) {
		mux.HandleFunc(path, func(rw http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Setup-Token")), []byte(w.token)) != 1 {
				http.Error(rw, `{"error":"Open the setup link shown in the Print Agent window."}`, http.StatusUnauthorized)
				return
			}
			w.mu.Lock()
			w.lastUse = time.Now()
			w.mu.Unlock()
			v, err := h(r)
			if err != nil {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(rw).Encode(map[string]string{"error": err.Error()})
				return
			}
			writeJSONResponse(rw, v)
		})
	}
	api("GET /api/setup/state", func(*http.Request) (any, error) { return setupState(), nil })
	api("POST /api/setup/check-printer", func(r *http.Request) (any, error) {
		var in setupInput
		if err := decodeSetup(r, &in); err != nil {
			return nil, err
		}
		return map[string]string{"label": "ok"}, checkSetupPrinter(in)
	})
	api("POST /api/setup/check-mailbox", func(r *http.Request) (any, error) {
		var in setupInput
		if err := decodeSetup(r, &in); err != nil {
			return nil, err
		}
		c, err := in.config()
		if err != nil {
			return nil, err
		}
		n, err := setupCheckMailbox(c)
		if err != nil {
			return nil, friendlyMailboxError(c, err)
		}
		return map[string]any{"emails": n}, nil
	})
	api("POST /api/setup/install", func(r *http.Request) (any, error) {
		var in setupInput
		if err := decodeSetup(r, &in); err != nil {
			return nil, err
		}
		c, err := in.config()
		if err != nil {
			return nil, err
		}
		if err := setupFinish(c); err != nil {
			return nil, err
		}
		printer := c.PrinterName
		if c.PrinterIP != "" {
			printer = "Network printer " + c.PrinterIP
		}
		return map[string]string{"printer": printer, "email": c.Email, "folder": mailFolder(c), "statusUrl": statusURL(c)}, nil
	})
	api("POST /api/setup/test-print", func(*http.Request) (any, error) {
		c, err := loadConfig()
		if err != nil {
			return nil, errors.New("finish the setup first")
		}
		if _, err := setupTestPage(c); err != nil {
			return nil, fmt.Errorf("the test page couldn't be sent to the printer: %v", err)
		}
		return map[string]bool{"sent": true}, nil
	})
	api("POST /api/setup/close", func(*http.Request) (any, error) {
		w.once.Do(func() { close(w.done) })
		return map[string]bool{"closed": true}, nil
	})
	return mux
}

// setupInput is what the wizard's form sends.
type setupInput struct {
	Printer        string `json:"printer"`   // an installed printer's name, or ""
	PrinterIP      string `json:"printerIp"` // or a network printer's IP address
	Email          string `json:"email"`
	Password       string `json:"password"` // "" keeps the saved one for the same mailbox
	AllowedSenders string `json:"allowedSenders"`
	Folder         string `json:"folder"` // Gmail label / mail folder; "" = INBOX
}

func decodeSetup(r *http.Request, in *setupInput) error {
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(in); err != nil {
		return errors.New("the form couldn't be read; reload the page")
	}
	in.Printer = strings.TrimSpace(in.Printer)
	in.PrinterIP = strings.TrimSpace(in.PrinterIP)
	in.Email = strings.TrimSpace(in.Email)
	in.Password = strings.TrimSpace(in.Password)
	in.Folder = strings.TrimSpace(in.Folder)
	if strings.EqualFold(in.Folder, "INBOX") {
		in.Folder = ""
	}
	return nil
}

// config is the settings the agent will use, keeping what was set before for
// everything the wizard doesn't ask (as "print-agent install" does).
func (in setupInput) config() (*Config, error) {
	old, _ := loadConfig()
	if old == nil {
		old = &Config{}
	}
	if in.Email == "" || !strings.Contains(in.Email, "@") {
		return nil, errors.New("enter the email address the files are sent to")
	}
	same := strings.EqualFold(in.Email, old.Email)
	c := &Config{
		Email:          in.Email,
		Password:       firstOf(in.Password, ifThen(same, old.Password)),
		IMAPHost:       firstOf(ifThen(same, old.IMAPHost), guessIMAPHost(in.Email)),
		PrinterIP:      in.PrinterIP,
		PrinterName:    ifThen(in.PrinterIP == "", in.Printer),
		Folder:         in.Folder,
		AllowedSenders: splitList(in.AllowedSenders),
		PollSeconds:    15,
		SMTPHost:       ifThen(same, old.SMTPHost),
		NoReplies:      old.NoReplies,
		StatusPort:     old.StatusPort,
		StatusKey:      firstOf(old.StatusKey, newStatusKey()),
		CloudURL:       old.CloudURL,
		CloudToken:     old.CloudToken,
	}
	if old.PollSeconds >= 5 {
		c.PollSeconds = old.PollSeconds
	}
	if c.Password == "" {
		return nil, errors.New("enter the app password")
	}
	return c, nil
}

func checkSetupPrinter(in setupInput) error {
	if in.PrinterIP != "" {
		if net.ParseIP(in.PrinterIP) == nil {
			return fmt.Errorf("%q isn't an IP address. It looks like 192.168.1.50: print the printer's network page to find it", in.PrinterIP)
		}
		if err := setupReachable(in.PrinterIP); err != nil {
			return fmt.Errorf("no printer answered at %s. Check that the printer is on, and that this computer is on the same Wi-Fi or network as the printer", in.PrinterIP)
		}
		return nil
	}
	if in.Printer == "" {
		return errors.New("choose your printer, or enter its IP address")
	}
	printers, err := setupListPrinters()
	if err != nil {
		return err
	}
	if _, ok := findPrinter(printers, in.Printer); !ok {
		return fmt.Errorf("the printer %q isn't on this computer any more; choose another one", in.Printer)
	}
	return nil
}

func friendlyMailboxError(c *Config, err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "cannot reach"):
		return errors.New("couldn't reach the mail server. Check that this computer is connected to the internet")
	case strings.Contains(msg, "login failed"):
		return fmt.Errorf("the email or app password is wrong. %s", loginHint(c))
	case strings.Contains(msg, "no folder or label"):
		return fmt.Errorf("there is no label called %q in this mailbox. Type it exactly as Gmail shows it on the left, or leave it empty to use the Inbox", mailFolder(c))
	}
	return fmt.Errorf("couldn't open the mailbox: %s. %s", msg, loginHint(c))
}

// finishSetup does what "print-agent install" does after its questions: adds
// a network printer, gets the PDF helper (Windows), copies the program to its
// place, saves the settings and starts the agent in the background.
func finishSetup(c *Config) error {
	if c.PrinterIP != "" {
		if err := setupReachable(c.PrinterIP); err != nil {
			return fmt.Errorf("no printer answered at %s. Check that it is on and on the same network as this computer", c.PrinterIP)
		}
		name, err := setupAddPrinter(c.PrinterIP)
		if err != nil {
			return err
		}
		c.PrinterName = name
	} else {
		printers, err := setupListPrinters()
		if err != nil {
			return err
		}
		p, ok := findPrinter(printers, c.PrinterName)
		if !ok {
			return fmt.Errorf("the printer %q isn't on this computer any more", c.PrinterName)
		}
		c.PrinterName = p.Name
	}
	if err := ensurePDFHelper(filepath.Dir(installPath())); err != nil {
		return fmt.Errorf("couldn't download the PDF printing helper (SumatraPDF): %v. Check the internet connection and try again", err)
	}
	_ = stopService()
	exe, err := installBinary()
	if err != nil {
		return fmt.Errorf("couldn't copy Print Agent into place: %v", err)
	}
	if err := saveConfig(c); err != nil {
		return err
	}
	if err := installService(exe); err != nil {
		return err
	}
	_ = createShortcut(exe) // nice to have: "Print Agent" in the Start menu to change settings later
	return nil
}

// setupState is what the wizard shows first: the printers, and the saved
// settings when Print Agent is set up already.
func setupState() map[string]any {
	type printer struct {
		Name       string `json:"name"`
		Connection string `json:"connection"`
	}
	list := []printer{}
	printersError := ""
	if ps, err := setupListPrinters(); err == nil {
		for _, p := range ps {
			list = append(list, printer{p.Name, p.Connection})
		}
	} else {
		printersError = err.Error()
	}
	current := map[string]any{}
	if c, err := loadConfig(); err == nil {
		current = map[string]any{
			"email":          c.Email,
			"hasPassword":    c.Password != "",
			"printer":        c.PrinterName,
			"printerIp":      c.PrinterIP,
			"allowedSenders": strings.Join(c.AllowedSenders, ", "),
			"folder":         c.Folder,
		}
	}
	host, _ := os.Hostname()
	return map[string]any{
		"version":       version,
		"os":            runtime.GOOS,
		"computer":      host,
		"printers":      list,
		"printersError": printersError,
		"current":       current,
	}
}
