package main

// TURN credentials from a VK Teams guest: register a guest, start an OK Calls
// conversation and take turn_server from the reply. No VK login, no call link.
// Tokens, aimsid and passwords stay out of logs and error texts.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	neturl "net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	"github.com/google/uuid"
)

const (
	vkAuthModeTeams = "teams"
	// Stands in for a call hash: there is no link in this mode, but the rest of
	// the client keys its credential cache and stream groups on it.
	teamsLinkPlaceholder = "vkteams"

	teamsBaseURL = "https://u.myteam.vmailru.net/api/v149"
	teamsOKURL   = "https://calls.okcdn.ru/fb.do"
	teamsAppKey  = "CIAPPDKGDIHBABABA"
	// After "zm" is a lowercase L, not a one.
	teamsWimKey = "ic1zmlWFTdkiTnkL"

	teamsUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

	teamsExpiryMargin     = 10 * time.Minute
	teamsMinInterval      = time.Second
	teamsRateLimitLockout = time.Minute
	teamsAttempts         = 3
	// If credentials keep failing, stop registering guests for a while.
	teamsBudgetWindow = 10 * time.Minute
	teamsBudget       = 20
	// Stored credentials closer to expiry would run out soon after connecting.
	teamsReuseMinLeft = 30 * time.Minute
)

// teamsPost returns the parsed JSON reply and its Date header.
type teamsPost func(ctx context.Context, url, contentType, body string, headers map[string]string) (map[string]interface{}, string, error)

var (
	teamsMu          sync.Mutex
	teamsLastFetch   time.Time
	teamsLockedUntil time.Time
	teamsRecent      []time.Time // registrations within teamsBudgetWindow

	teamsNewPost    = newTeamsPost
	teamsRetryDelay = time.Second
)

// fetchTeamsCredentials takes stored credentials first, so a reconnect does not
// register a new guest. Registrations run one at a time.
func fetchTeamsCredentials(ctx context.Context, _ string, streamID int) (TurnCredentials, error) {
	cacheID := getCacheID(streamID)

	teamsMu.Lock()
	defer teamsMu.Unlock()

	if creds, ok := loadTeamsStored(cacheID, time.Now()); ok {
		log.Printf("[STREAM %d] [VK Teams] Credentials from the cache: TURN %s", streamID, strings.Join(creds.ServerAddrs, ", "))
		return creds, nil
	}

	var lastErr error
	for attempt := 1; attempt <= teamsAttempts; attempt++ {
		if err := teamsWait(ctx, attempt); err != nil {
			return TurnCredentials{}, err
		}
		post, err := teamsNewPost()
		if err != nil {
			return TurnCredentials{}, err
		}
		log.Printf("[STREAM %d] [VK Teams] Registering a guest and starting a call (attempt %d/%d)...", streamID, attempt, teamsAttempts)
		creds, err := mintTeamsCredentials(ctx, post, time.Now)
		teamsLastFetch = time.Now()
		teamsRecent = append(teamsRecent, teamsLastFetch)
		if err == nil {
			log.Printf("[STREAM %d] [VK Teams] Credentials received: TURN %s, valid for %v",
				streamID, strings.Join(creds.ServerAddrs, ", "), time.Until(creds.ExpiresAt).Truncate(time.Minute))
			saveTeamsStored(cacheID, creds)
			return creds, nil
		}
		lastErr = err
		log.Printf("[STREAM %d] [VK Teams] Failed: %v", streamID, err)
		if ctx.Err() != nil {
			break
		}
		if strings.Contains(strings.ToLower(err.Error()), "rate limit") {
			teamsLockedUntil = time.Now().Add(teamsRateLimitLockout)
			break
		}
	}
	return TurnCredentials{}, lastErr
}

// teamsWait is called under teamsMu.
func teamsWait(ctx context.Context, attempt int) error {
	if left := time.Until(teamsLockedUntil); left > 0 {
		return fmt.Errorf("VK Teams: rate limit pause, %v left", left.Truncate(time.Second))
	}

	recent := teamsRecent[:0]
	for _, t := range teamsRecent {
		if time.Since(t) < teamsBudgetWindow {
			recent = append(recent, t)
		}
	}
	teamsRecent = recent
	if len(teamsRecent) >= teamsBudget {
		return fmt.Errorf("VK Teams: too many registrations (%d in %v), waiting", len(teamsRecent), teamsBudgetWindow)
	}

	wait := teamsMinInterval - time.Since(teamsLastFetch)
	if attempt > 1 {
		wait = time.Duration(attempt-1) * teamsRetryDelay
	}
	if wait <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

func newTeamsPost() (teamsPost, error) {
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(),
		tlsclient.WithTimeoutSeconds(20),
		tlsclient.WithClientProfile(profiles.Chrome_146),
		tlsclient.WithCookieJar(tlsclient.NewCookieJar()),
	)
	if err != nil {
		return nil, fmt.Errorf("VK Teams: create tls client: %w", err)
	}

	return func(ctx context.Context, url, contentType, body string, headers map[string]string) (map[string]interface{}, string, error) {
		req, err := fhttp.NewRequestWithContext(ctx, "POST", url, strings.NewReader(body))
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("User-Agent", teamsUserAgent)
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Origin", "https://myteam.mail.ru")
		req.Header.Set("Referer", "https://myteam.mail.ru/")
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, "", err
		}
		defer resp.Body.Close()

		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, "", err
		}
		var out map[string]interface{}
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, "", fmt.Errorf("HTTP %d, reply is not JSON", resp.StatusCode)
		}
		return out, resp.Header.Get("Date"), nil
	}, nil
}

// mintTeamsCredentials: guest, session, calls token, anonymous OK login, call.
func mintTeamsCredentials(ctx context.Context, post teamsPost, now func() time.Time) (TurnCredentials, error) {
	deviceID := uuid.NewString()
	var serverDate string

	call := func(step, url, contentType, body string, headers map[string]string) (map[string]interface{}, error) {
		resp, date, err := post(ctx, url, contentType, body, headers)
		if err != nil {
			return nil, fmt.Errorf("VK Teams %s: %w", step, err)
		}
		serverDate = date
		return resp, nil
	}
	postJSON := func(step, path string, payload interface{}, headers map[string]string) (map[string]interface{}, error) {
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("VK Teams %s: %w", step, err)
		}
		return call(step, teamsBaseURL+path, "application/json", string(body), headers)
	}
	postForm := func(step, url string, form neturl.Values) (map[string]interface{}, error) {
		return call(step, url, "application/x-www-form-urlencoded", form.Encode(), nil)
	}
	need := func(step string, resp map[string]interface{}, key string) (string, error) {
		if v, ok := teamsFind(resp, key).(string); ok && v != "" {
			return v, nil
		}
		return "", fmt.Errorf("VK Teams %s: no %s in the reply (%s)", step, key, teamsErrorSummary(resp))
	}

	resp, err := postJSON("guest", "/rapi/auth/guest", map[string]interface{}{
		"reqId":  fmt.Sprintf("78200-%d", now().Unix()),
		"params": map[string]interface{}{"name": generateName(), "scopes": []string{"calls/probe"}},
	}, nil)
	if err != nil {
		return TurnCredentials{}, err
	}
	guestToken, err := need("guest", resp, "token")
	if err != nil {
		return TurnCredentials{}, err
	}
	sn, err := need("guest", resp, "sn")
	if err != nil {
		return TurnCredentials{}, err
	}

	resp, err = postForm("startSession", teamsBaseURL+"/wim/aim/startSession", neturl.Values{
		"ts":             {strconv.FormatInt(now().Unix(), 10)},
		"a":              {guestToken},
		"userSn":         {sn},
		"k":              {teamsWimKey},
		"view":           {"online"},
		"clientName":     {"webVKTeams"},
		"language":       {"en-US"},
		"deviceId":       {deviceID},
		"sessionTimeout": {"2592000"},
		"assertCaps":     {"094613584C7F11D18222444553540000,0946135C4C7F11D18222444553540000"},
		"events":         {"myInfo,presence,webrtcMsg"},
	})
	if err != nil {
		return TurnCredentials{}, err
	}
	aimsid, err := need("startSession", resp, "aimsid")
	if err != nil {
		return TurnCredentials{}, err
	}

	resp, err = postJSON("getAuthToken", "/rapi/okcalls/getAuthToken", map[string]interface{}{
		"reqId":  fmt.Sprintf("10711-%d", now().Unix()),
		"aimsid": aimsid,
	}, map[string]string{"X-Teams-Aimsid": aimsid})
	if err != nil {
		return TurnCredentials{}, err
	}
	authToken, err := need("getAuthToken", resp, "token")
	if err != nil {
		return TurnCredentials{}, err
	}

	sessionData, err := json.Marshal(map[string]interface{}{
		"version":        3,
		"device_id":      deviceID,
		"client_version": "1.1",
		"client_type":    "SDK_JS",
		"auth_token":     authToken,
	})
	if err != nil {
		return TurnCredentials{}, fmt.Errorf("VK Teams anonymLogin: %w", err)
	}
	resp, err = postForm("anonymLogin", teamsOKURL, neturl.Values{
		"method":          {"auth.anonymLogin"},
		"application_key": {teamsAppKey},
		"format":          {"JSON"},
		"session_data":    {string(sessionData)},
	})
	if err != nil {
		return TurnCredentials{}, err
	}
	sessionKey, err := need("anonymLogin", resp, "session_key")
	if err != nil {
		return TurnCredentials{}, err
	}

	resp, err = postForm("startConversation", teamsOKURL, neturl.Values{
		"method":          {"vchat.startConversation"},
		"application_key": {teamsAppKey},
		"format":          {"JSON"},
		"session_key":     {sessionKey},
		"anonymToken":     {authToken},
		"conversationId":  {uuid.NewString()},
		"isVideo":         {"false"},
		"protocolVersion": {"6"},
		"createJoinLink":  {"true"},
	})
	if err != nil {
		return TurnCredentials{}, err
	}
	turn, ok := teamsFind(resp, "turn_server").(map[string]interface{})
	if !ok {
		return TurnCredentials{}, fmt.Errorf("VK Teams startConversation: no turn_server in the reply (%s)", teamsErrorSummary(resp))
	}
	user, _ := turn["username"].(string)
	pass, _ := turn["credential"].(string)
	var urls []string
	if list, ok := turn["urls"].([]interface{}); ok {
		for _, item := range list {
			if s, ok := item.(string); ok {
				urls = append(urls, s)
			}
		}
	}
	addresses := turnURLsToAddresses(urls)
	if user == "" || pass == "" || len(addresses) == 0 {
		return TurnCredentials{}, fmt.Errorf("VK Teams startConversation: incomplete turn_server")
	}

	return TurnCredentials{
		Username:    user,
		Password:    pass,
		ServerAddrs: addresses,
		ExpiresAt:   teamsExpiry(user, serverDate, now()),
	}, nil
}

// The username starts with the expiry as unix time by the server's clock; the
// Date header keeps a wrong router clock out of the remaining lifetime.
func teamsExpiry(username, serverDate string, now time.Time) time.Time {
	fallback := now.Add(credentialLifetime - cacheSafetyMargin)
	head, _, _ := strings.Cut(username, ":")
	unix, err := strconv.ParseInt(head, 10, 64)
	if err != nil {
		return fallback
	}
	serverNow := now
	if t, err := fhttp.ParseTime(serverDate); err == nil {
		serverNow = t
	}
	left := time.Unix(unix, 0).Sub(serverNow) - teamsExpiryMargin
	if left <= 0 || left > 48*time.Hour {
		return fallback
	}
	return now.Add(left)
}

// teamsFind returns the first non-empty value of key at any depth.
func teamsFind(node interface{}, key string) interface{} {
	switch v := node.(type) {
	case map[string]interface{}:
		if found, ok := v[key]; ok && found != nil && found != "" {
			return found
		}
		for _, child := range v {
			if found := teamsFind(child, key); found != nil {
				return found
			}
		}
	case []interface{}:
		for _, child := range v {
			if found := teamsFind(child, key); found != nil {
				return found
			}
		}
	}
	return nil
}

// Only error codes and texts: the rest of a reply may carry tokens.
func teamsErrorSummary(resp map[string]interface{}) string {
	var parts []string
	for _, key := range []string{"error_code", "error_msg", "code", "statusCode", "statusText", "reason"} {
		switch v := teamsFind(resp, key).(type) {
		case string:
			parts = append(parts, key+"="+truncateVKCallsLog(v, 120))
		case float64:
			parts = append(parts, key+"="+strconv.FormatInt(int64(v), 10))
		}
	}
	if len(parts) == 0 {
		return "no error code"
	}
	return strings.Join(parts, ", ")
}
