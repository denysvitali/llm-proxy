package server

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"strings"
	"time"
)

// beginLoginPage answers 503 when the account manager is absent; otherwise it
// sets the login page headers and reports that the handler may write the page.
func beginLoginPage(w http.ResponseWriter, present bool, account string) bool {
	if !present {
		http.Error(w, account+" sign-in is unavailable", http.StatusServiceUnavailable)
		return false
	}
	loginHeaders(w)
	return true
}

// serveLoginPage writes a static sign-in page for a present account manager.
func serveLoginPage(w http.ResponseWriter, present bool, account, page string) {
	if beginLoginPage(w, present, account) {
		_, _ = fmt.Fprint(w, page)
	}
}

// deviceLoginFlow is a device-code sign-in whose provider announces progress
// (codes and links) while the user approves it elsewhere.
type deviceLoginFlow struct {
	account     string // e.g. "Codex account", for the unavailable error
	present     bool   // whether the account manager exists
	startPage   string // GET page offering the sign-in button
	waitingPage string // opening HTML, ending inside the progress log <div>
	retryPath   string
	readyPage   string // closing paragraphs after a successful sign-in
	login       func(ctx context.Context, announce func(string)) error
	onSuccess   func() // optional; runs before readyPage is written
}

// registerDeviceLogin serves flow's start page on GET path and runs the
// sign-in on POST path, which is also the retry link.
func registerDeviceLogin(mux *http.ServeMux, path string, flow deviceLoginFlow) {
	flow.retryPath = path
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
		serveLoginPage(w, flow.present, flow.account, flow.startPage)
	})
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		serveDeviceLogin(w, r, flow)
	})
}

// serveDeviceLogin streams flow's sign-in progress until it reaches a
// terminal outcome and prints the matching closing HTML.
func serveDeviceLogin(w http.ResponseWriter, r *http.Request, flow deviceLoginFlow) {
	if !beginLoginPage(w, flow.present, flow.account) {
		return
	}
	ctx := r.Context()
	flush := loginFlusher(w)
	_, _ = fmt.Fprint(w, flow.waitingPage)
	flush()
	outcome, err := streamDeviceLogin(ctx, w, flush, func(messages chan<- string) error {
		return flow.login(ctx, func(message string) {
			select {
			case messages <- message:
			case <-ctx.Done():
			}
		})
	})
	switch outcome {
	case loginFailed:
		_, _ = fmt.Fprintf(w, `</div><p class="err">Sign-in failed: %s</p><p><a href="%s">Try again</a> · <a href="/">Dashboard</a></p></section></main></body></html>`, html.EscapeString(err.Error()), flow.retryPath)
	case loginSucceeded:
		if flow.onSuccess != nil {
			flow.onSuccess()
		}
		_, _ = fmt.Fprint(w, `</div>`+flow.readyPage+`</section></main></body></html>`)
	default:
		return
	}
	flush()
}

func loginHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

// loginOutcome is the state of a streaming browser sign-in after its page has
// been shown:
//
//	waiting --progress message / heartbeat--> waiting
//	waiting --login returns nil-------------> succeeded
//	waiting --login returns an error--------> failed
//	waiting --5 minutes elapse (WorkBuddy)--> timed-out
//	waiting --client disconnects------------> client-gone
//
// Every state but waiting is terminal. Handlers print the matching closing
// HTML for succeeded, failed, and timed-out; client-gone prints nothing.
type loginOutcome int

const (
	loginWaiting loginOutcome = iota
	loginSucceeded
	loginFailed
	loginTimedOut
	loginClientGone
)

func (o loginOutcome) String() string {
	switch o {
	case loginWaiting:
		return "waiting"
	case loginSucceeded:
		return "succeeded"
	case loginFailed:
		return "failed"
	case loginTimedOut:
		return "timed-out"
	case loginClientGone:
		return "client-gone"
	default:
		return "unknown"
	}
}

func (o loginOutcome) terminal() bool {
	return o != loginWaiting
}

// loginResultOutcome maps a finished login call to its terminal outcome.
func loginResultOutcome(err error) loginOutcome {
	if err != nil {
		return loginFailed
	}
	return loginSucceeded
}

// streamDeviceLogin runs login and holds the waiting state until it ends:
// progress messages and heartbeats are written and flushed, and the first
// terminal event is returned together with the login error, if any. The
// caller prints the closing HTML.
func streamDeviceLogin(ctx context.Context, w http.ResponseWriter, flush func(), login func(messages chan<- string) error) (loginOutcome, error) {
	messages := make(chan string, 8)
	result := make(chan error, 1)
	go func() {
		result <- login(messages)
	}()
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case message := <-messages:
			writeLoginMessage(w, message)
		case err := <-result:
			return loginResultOutcome(err), err
		case <-heartbeat.C:
			_, _ = fmt.Fprint(w, "<!-- waiting -->")
		case <-ctx.Done():
			return loginClientGone, nil
		}
		flush()
	}
}

// loginFlusher flushes w when it supports streaming and is a no-op otherwise.
func loginFlusher(w http.ResponseWriter) func() {
	flusher, canFlush := w.(http.Flusher)
	return func() {
		if canFlush {
			flusher.Flush()
		}
	}
}

func writeLoginMessage(w http.ResponseWriter, message string) {
	if target, ok := strings.CutPrefix(message, "Open: "); ok {
		escaped := html.EscapeString(target)
		_, _ = fmt.Fprintf(w, `<div><a href="%s" target="_blank" rel="noreferrer">Continue in browser</a></div>`, escaped)
		return
	}
	_, _ = fmt.Fprintf(w, `<div>%s</div>`, html.EscapeString(message))
}
