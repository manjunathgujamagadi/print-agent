package main

import (
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const testEmail = "From: Shop <Orders@Example.com>\r\n" +
	"To: printer@example.com\r\n" +
	"Subject: Order 42\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=b1\r\n" +
	"\r\n" +
	"--b1\r\n" +
	"Content-Type: text/plain\r\n" +
	"\r\n" +
	"Please print.\r\n" +
	"--b1\r\n" +
	"Content-Type: application/pdf; name=\"invoice.pdf\"\r\n" +
	"Content-Disposition: attachment; filename=\"invoice.pdf\"\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"\r\n" +
	"JVBERi0xLjQKJSVFT0YK\r\n" +
	"--b1\r\n" +
	"Content-Type: application/zip; name=\"data.zip\"\r\n" +
	"Content-Disposition: attachment; filename=\"data.zip\"\r\n" +
	"\r\n" +
	"zipdata\r\n" +
	"--b1\r\n" +
	"Content-Type: image/jpeg; name=\"photo.JPG\"\r\n" +
	"Content-Disposition: inline\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"\r\n" +
	"PHOTO\r\n" +
	"--b1--\r\n"

// testEmailWithPhoto is testEmail with a real JPEG as the photo.
func testEmailWithPhoto(t *testing.T) string {
	return strings.Replace(testEmail, "PHOTO", base64.StdEncoding.EncodeToString(testJPEG(t, 40, 20, 1)), 1)
}

type printed struct{ name, content string }

func capturePrints(t *testing.T) *[]printed {
	t.Helper()
	var got []printed
	orig := printFn
	printFn = func(c *Config, path, title string) (string, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, printed{title, string(data)})
		return "job-" + title, nil
	}
	t.Cleanup(func() { printFn = orig })
	return &got
}

func TestPrintsOnlyPrintableAttachments(t *testing.T) {
	got := capturePrints(t)
	r, err := printAttachments(&Config{}, strings.NewReader(testEmailWithPhoto(t)))
	if err != nil {
		t.Fatal(err)
	}
	if len(*got) != 2 || !reflect.DeepEqual((*got)[0], printed{"invoice.pdf", "%PDF-1.4\n%%EOF\n"}) {
		t.Fatalf("printed %q", *got)
	}
	if photo := (*got)[1]; photo.name != "photo.JPG" || !strings.HasPrefix(photo.content, "%PDF-") {
		t.Fatalf("the photo was not printed as a PDF: %q", photo.name)
	}
	if r.From != "orders@example.com" || r.Subject != "Order 42" || r.Status != statusPrinting || len(r.Files) != 3 {
		t.Fatalf("request = %+v", r)
	}
	if f := r.Files[1]; f.Name != "data.zip" || f.Status != statusIgnored {
		t.Fatalf("zip file recorded as %+v, want skipped", f)
	}
}

func TestAllowedSenders(t *testing.T) {
	got := capturePrints(t)
	printAttachments(&Config{AllowedSenders: []string{"someone@else.com"}}, strings.NewReader(testEmailWithPhoto(t)))
	if len(*got) != 0 {
		t.Fatalf("printed %q for a sender that is not allowed", *got)
	}
	printAttachments(&Config{AllowedSenders: splitList("someone@else.com, ORDERS@example.com")}, strings.NewReader(testEmailWithPhoto(t)))
	if len(*got) != 2 {
		t.Fatalf("allowed sender (case-insensitive) printed %d files, want 2", len(*got))
	}
}

func TestGuessIMAPHost(t *testing.T) {
	for email, want := range map[string]string{
		"a@gmail.com":   "imap.gmail.com",
		"a@Zoho.in":     "imap.zoho.in",
		"a@company.com": "imap.company.com",
		"a@hotmail.com": "outlook.office365.com",
	} {
		if got := guessIMAPHost(email); got != want {
			t.Errorf("guessIMAPHost(%q) = %q, want %q", email, got, want)
		}
	}
}

func TestTestPageIsValidPDF(t *testing.T) {
	pdf := testPagePDF([]string{"Title (1)", `Back\slash`})
	if _, err := exec.LookPath("pdfinfo"); err != nil {
		t.Skip("pdfinfo not installed")
	}
	path := filepath.Join(t.TempDir(), "test.pdf")
	os.WriteFile(path, pdf, 0o600)
	out, err := exec.Command("pdfinfo", path).CombinedOutput()
	if err != nil || !strings.Contains(strings.Join(strings.Fields(string(out)), " "), "Pages: 1") {
		t.Fatalf("pdfinfo: %v\n%s", err, out)
	}
	if text, _ := exec.Command("pdftotext", path, "-").Output(); !strings.Contains(string(text), `Back\slash`) {
		t.Fatalf("text not found in test page: %q", text)
	}
}

// A print system that refuses jobs (CUPS stopped, printer queue missing) must
// not lose the email: printAttachments asks to try again, and the retry
// doesn't print twice the files that were already queued.
func TestRetriesWhenThePrintSystemRefuses(t *testing.T) {
	email := "Message-ID: <retry-1@example.com>\r\n" + testEmailWithPhoto(t)
	var calls []string
	orig := printFn
	t.Cleanup(func() { printFn = orig; delete(queuedParts, "retry-1@example.com") })

	// The PDF is queued, then the print system stops before the photo.
	printFn = func(c *Config, path, title string) (string, error) {
		calls = append(calls, title)
		if title == "photo.JPG" {
			return "", errors.New("lp: scheduler not responding")
		}
		return "job-" + title, nil
	}
	r, err := printAttachments(&Config{}, strings.NewReader(email))
	if r != nil || !isRetry(err) {
		t.Fatalf("got %v, %v; want a retry", r, err)
	}

	// Next round: the print system is back. Only the photo is sent.
	calls = nil
	printFn = func(c *Config, path, title string) (string, error) {
		calls = append(calls, title)
		return "job-" + title, nil
	}
	r, err = printAttachments(&Config{}, strings.NewReader(email))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, []string{"photo.JPG"}) {
		t.Fatalf("printed %v on the retry, want only the photo", calls)
	}
	var queued []string
	for _, f := range r.Files {
		if f.Status == statusPrinting {
			queued = append(queued, f.Name+"="+f.job)
		}
	}
	if !reflect.DeepEqual(queued, []string{"invoice.pdf=job-invoice.pdf", "photo.JPG=job-photo.JPG"}) {
		t.Fatalf("followed %v", queued)
	}
	if _, left := queuedParts["retry-1@example.com"]; left {
		t.Fatal("the retry record must be cleared once the email is done")
	}
}

// A file that can't be turned into a PDF is a problem with the email itself,
// not the printer: it is reported, not retried forever.
func TestBrokenPhotoIsNotRetried(t *testing.T) {
	capturePrints(t)
	r, err := printAttachments(&Config{}, strings.NewReader(testEmail)) // "PHOTO" is not a JPEG
	if err != nil || isRetry(err) {
		t.Fatalf("err = %v", err)
	}
	if r.Files[len(r.Files)-1].Status != statusFailed {
		t.Fatalf("photo: %+v", r.Files[len(r.Files)-1])
	}
}
