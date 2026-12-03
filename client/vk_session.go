package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	neturl "net/url"
	"os"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	"github.com/google/uuid"
)

// Credentials as a logged-in VK user, for calls VK no longer lets anonymous
// guests into. The account's web session cookie is exchanged for a web token,
// that for a call token, and the call token logs in to OK.ru, whose session
// joins the call as the account instead of as a guest.

// The Cookie header a logged-in browser sends to login.vk.ru, from
// QWDTT_VK_COOKIE: remixsid alone is refused, it takes login.vk.ru's own p as
// well. Empty means the anonymous paths.
var vkSessionCookie string

var errVKSessionRejected = errors.New("FATAL_VK_LOGIN: VK no longer accepts the session cookie")

const (
	vkSessionHost       = "vk.ru"
	vkSessionAppID      = "6287487"
	vkSessionAPIVersion = "5.280"
)

type vkSession struct {
	ctx    context.Context
	client tlsclient.HttpClient
}

func newVKSession(ctx context.Context) (*vkSession, error) {
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(),
		tlsclient.WithTimeoutSeconds(20),
		tlsclient.WithClientProfile(profiles.Chrome_146),
	)
	if err != nil {
		return nil, fmt.Errorf("VK session: create tls client: %w", err)
	}
	return &vkSession{ctx: ctx, client: client}, nil
}

// The responses carry tokens, so errors quote VK's code and message only.
func (s *vkSession) post(step, endpoint string, form neturl.Values, bearer string, withCookie bool) (map[string]interface{}, error) {
	req, err := fhttp.NewRequestWithContext(s.ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", step, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", vkCallsProfile.UserAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Origin", "https://"+vkSessionHost)
	req.Header.Set("Referer", "https://"+vkSessionHost+"/")
	if withCookie {
		req.Header.Set("Cookie", vkSessionCookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", step, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s: HTTP %d", step, resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", step, err)
	}
	var out map[string]interface{}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("%s: HTTP %d, not JSON", step, resp.StatusCode)
	}
	return out, nil
}

func (s *vkSession) webToken() (string, error) {
	resp, err := s.post("web_token", "https://login."+vkSessionHost+"/?act=web_token",
		neturl.Values{"version": {"1"}, "app_id": {vkSessionAppID}}, "", true)
	if err != nil {
		return "", err
	}
	token, _ := extractVKCallsStr(resp, "data", "access_token")
	if token != "" {
		return token, nil
	}
	if info, _ := resp["error_info"].(string); info == "unauthorized" {
		return "", errVKSessionRejected
	}
	return "", fmt.Errorf("web_token: no access token in the answer")
}

func (s *vkSession) api(token, method string) (map[string]interface{}, error) {
	resp, err := s.post(method, "https://api."+vkSessionHost+"/method/"+method,
		neturl.Values{"v": {vkSessionAPIVersion}, "env": {"production"}}, token, true)
	if err != nil {
		return nil, err
	}
	if errObj, ok := resp["error"].(map[string]interface{}); ok {
		code := vkErrorCode(errObj["error_code"])
		if code == 5 { // user authorization failed
			return nil, errVKSessionRejected
		}
		msg, _ := errObj["error_msg"].(string)
		return nil, fmt.Errorf("%s: error_code=%d %s", method, code, msg)
	}
	return resp, nil
}

// A call of the account's own, for its join link: the hash a tunnel needs.
func (s *vkSession) newCall(token string) (string, error) {
	resp, err := s.api(token, "calls.start")
	if err != nil {
		return "", err
	}
	link, _ := extractVKCallsStr(resp, "response", "join_link")
	hashes := ParseHashes(link)
	if len(hashes) != 1 {
		return "", fmt.Errorf("calls.start: no join link in the answer")
	}
	return hashes[0], nil
}

func getVKCredsViaSession(ctx context.Context, link string, streamID int) (string, string, []string, error) {
	s, err := newVKSession(ctx)
	if err != nil {
		return "", "", nil, err
	}
	webToken, err := s.webToken()
	if err != nil {
		return "", "", nil, err
	}

	resp, err := s.api(webToken, "calls.getSettings")
	if err != nil {
		return "", "", nil, err
	}
	appKey, _ := extractVKCallsStr(resp, "response", "settings", "public_key")
	if appKey == "" {
		appKey = "CGMMEJLGDIHBABABA"
	}

	resp, err = s.api(webToken, "messages.getCallToken")
	if err != nil {
		return "", "", nil, err
	}
	callToken, _ := extractVKCallsStr(resp, "response", "token")
	okBase, _ := extractVKCallsStr(resp, "response", "api_base_url")
	if callToken == "" || okBase == "" {
		return "", "", nil, fmt.Errorf("messages.getCallToken: no token or api_base_url")
	}
	okBase = strings.TrimRight(okBase, "/")
	if !strings.HasSuffix(okBase, "/fb.do") {
		okBase += "/fb.do"
	}

	ok := func(step string, form neturl.Values) (map[string]interface{}, error) {
		form.Set("application_key", appKey)
		form.Set("format", "JSON")
		resp, err := s.post(step, okBase, form, "", false)
		if err != nil {
			return nil, err
		}
		if code := vkErrorCode(resp["error_code"]); code != 0 {
			msg, _ := resp["error_msg"].(string)
			// A link to a call that no longer exists, as OK.ru puts it.
			if strings.Contains(msg, "join_link.") {
				return nil, &CallUnavailableError{Code: code, Message: msg}
			}
			return nil, fmt.Errorf("%s: error_code=%d %s", step, code, msg)
		}
		return resp, nil
	}

	session, _ := json.Marshal(map[string]interface{}{
		"version":        3,
		"device_id":      uuid.New().String(),
		"client_version": "1.1",
		"client_type":    "SDK_JS",
		"auth_token":     callToken,
	})
	resp, err = ok("auth.anonymLogin", neturl.Values{"method": {"auth.anonymLogin"}, "session_data": {string(session)}})
	if err != nil {
		return "", "", nil, err
	}
	sessionKey, _ := extractVKCallsStr(resp, "session_key")
	if sessionKey == "" {
		return "", "", nil, fmt.Errorf("auth.anonymLogin: no session_key")
	}

	resp, err = ok("vchat.joinConversationByLink", neturl.Values{
		"method":          {"vchat.joinConversationByLink"},
		"session_key":     {sessionKey},
		"joinLink":        {link},
		"isVideo":         {"false"},
		"isAudio":         {"false"},
		"protocolVersion": {"5"},
		"capabilities":    {"2F7F"},
	})
	if err != nil {
		return "", "", nil, err
	}
	user, _ := extractVKCallsStr(resp, "turn_server", "username")
	pass, _ := extractVKCallsStr(resp, "turn_server", "credential")
	addrs := parseVKCallsTURNAddresses(resp)
	if user == "" || pass == "" || len(addrs) == 0 {
		return "", "", nil, fmt.Errorf("vchat.joinConversationByLink: no TURN server in the answer")
	}

	log.Printf("[STREAM %d] [VK Session] Joined as the logged-in account, TURN urls=%d", streamID, len(addrs))
	return user, pass, addrs, nil
}

// For LuCI: the cookie arrives on stdin, as a link does for -parse-link, and
// the answer is one line of JSON. A cookie VK refuses is an answer, not an
// error; only failing to ask is.
func runVKSession(action string) int {
	if action != "check" && action != "new-call" {
		fmt.Fprintf(os.Stderr, "-vk-session: unknown action %q\n", action)
		return 1
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	vkSessionCookie = strings.TrimSpace(string(raw))

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out := map[string]interface{}{"active": true}
	s, err := newVKSession(ctx)
	if err == nil {
		var token string
		if token, err = s.webToken(); err == nil && action == "new-call" {
			out["hash"], err = s.newCall(token)
		}
	}
	if errors.Is(err, errVKSessionRejected) {
		out = map[string]interface{}{"active": false}
	} else if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	json.NewEncoder(os.Stdout).Encode(out)
	return 0
}
