package deveco

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	log "github.com/sirupsen/logrus"
)

const LoginWait = 10 * time.Minute

// BrowserLogin owns a loopback listener. Wait consumes the single callback and
// releases the listener on success, failure, timeout or context cancellation.
type BrowserLogin struct {
	State    string
	URL      string
	listener net.Listener
}

func StartBrowser(port int) (*BrowserLogin, error) {
	if err := CheckRegion(); err != nil {
		return nil, err
	}
	ports := []int{10101, 34567, 34568, 34569, 34570}
	if port != 0 {
		if !slices.Contains(ports, port) {
			return nil, errors.New("DevEco callback port must be 10101 or 34567-34570")
		}
		ports = []int{port}
	}
	if !agreementsAccepted() {
		return nil, errors.New("accept the product agreements in DevEco Studio or run `deveco auth consent --accept` on this machine before signing in")
	}
	state, err := misc.GenerateRandomState()
	if err != nil {
		return nil, errors.New("could not generate DevEco login state")
	}
	for _, candidate := range ports {
		listener, errListen := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(candidate))
		if errListen == nil {
			return &BrowserLogin{
				State:    state,
				URL:      fmt.Sprintf("%s/console/DevEcoIDE/apply?port=%d&appid=%s&code=%s", BaseURL, candidate, appID, state),
				listener: listener,
			}, nil
		}
	}
	return nil, fmt.Errorf("no available DevEco loopback port among %v", ports)
}

type callbackResult struct {
	token string
	err   error
}

func callbackHandler(state string, result chan<- callbackResult) http.HandlerFunc {
	var claimed atomic.Bool
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		raw := r.URL.RawQuery
		switch r.Method {
		case http.MethodGet:
		case http.MethodPost:
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if form := strings.TrimSpace(string(body)); form != "" {
				raw = form
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		params, err := url.ParseQuery(raw)
		if err != nil || len(params["code"]) != 1 || params.Get("code") != state || len(params["tempToken"]) > 1 || len(params["siteId"]) > 1 || len(params["quit"]) > 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !claimed.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		var callback callbackResult
		switch {
		case params.Get("quit") == "true" || params.Get("quit") == "access_denied":
			callback.err = errors.New("DevEco login cancelled in the browser")
		case params.Get("tempToken") == "" || params.Get("siteId") == "":
			callback.err = errors.New("DevEco callback missing temporary token or site")
		case params.Get("siteId") != "1":
			callback.err = errors.New(chinaOnly)
		default:
			callback.token = params.Get("tempToken")
		}
		page := "loginSuccess"
		if callback.err != nil {
			page = "loginFailed"
		}
		w.Header().Set("Location", BaseURL+"/console/DevEcoCode/"+page)
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusFound)
		// Wait closes active connections, including any stalled form posts.
		_ = http.NewResponseController(w).Flush()
		result <- callback
	}
}

func (login *BrowserLogin) Wait(ctx context.Context) (string, error) {
	result := make(chan callbackResult, 1)
	server := &http.Server{Handler: callbackHandler(login.State, result)}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := server.Serve(login.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Debug("DevEco loopback server stopped unexpectedly")
		}
	}()
	defer func() {
		if err := server.Close(); err != nil {
			log.Debug("could not close DevEco loopback server")
		}
		<-stopped
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(LoginWait):
		return "", errors.New("timed out waiting for DevEco browser login")
	case <-stopped:
		return "", errors.New("DevEco loopback server stopped")
	case callback := <-result:
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return callback.token, callback.err
	}
}
