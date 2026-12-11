// SPDX-License-Identifier: MIT

package proxy

// TURN-креды через гостевой вход VK Teams (перенесено из go_client
// SpaceNeuroX/proxy-turn-vk-android, creds_teams.go). Гость → сессия → токен
// звонков → анонимный вход в OK Calls → свой звонок, из ответа берём
// turn_server. Ни аккаунта VK, ни ссылки на звонок не нужно: профиль qWDTT без
// hashes получает vkLink = "vkteams", и GetVKCreds уходит сюда.
//
// Токены, aimsid и пароли в лог не пишем.

import (
	"bytes"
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
	"github.com/google/uuid"
)

const (
	// TeamsLinkPlaceholder стоит в профиле вместо хеша звонка.
	TeamsLinkPlaceholder = "vkteams"

	teamsBaseURL = "https://u.myteam.vmailru.net/api/v149"
	teamsOKURL   = "https://calls.okcdn.ru/fb.do"
	teamsAppKey  = "CIAPPDKGDIHBABABA"
	teamsWimKey  = "ic1zmlWFTdkiTnkL"
	teamsUA      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

	teamsMinInterval  = time.Second
	teamsBudgetWindow = 10 * time.Minute
	teamsBudget       = 20
	teamsAttempts     = 3
)

var (
	teamsMu        sync.Mutex
	teamsLastFetch time.Time
	teamsRecent    []time.Time
)

// isTeamsLink - профиль работает через VK Teams, а не через ссылку на звонок.
func isTeamsLink(linkID string) bool {
	return strings.EqualFold(strings.TrimSpace(linkID), TeamsLinkPlaceholder)
}

// getVKCredsViaTeams регистрирует гостя и создаёт звонок. Регистрации идут по
// одной, не чаще раза в секунду и не больше teamsBudget за teamsBudgetWindow.
func getVKCredsViaTeams() (*TURNCreds, error) {
	teamsMu.Lock()
	defer teamsMu.Unlock()

	var lastErr error
	for attempt := 1; attempt <= teamsAttempts; attempt++ {
		recent := teamsRecent[:0]
		for _, t := range teamsRecent {
			if time.Since(t) < teamsBudgetWindow {
				recent = append(recent, t)
			}
		}
		teamsRecent = recent
		if len(teamsRecent) >= teamsBudget {
			return nil, fmt.Errorf("vkteams: слишком много регистраций (%d за %v)", len(teamsRecent), teamsBudgetWindow)
		}
		wait := teamsMinInterval - time.Since(teamsLastFetch)
		if attempt > 1 {
			wait = time.Duration(attempt-1) * time.Second
		}
		if wait > 0 {
			time.Sleep(wait)
		}
		creds, err := mintTeamsCreds()
		teamsLastFetch = time.Now()
		teamsRecent = append(teamsRecent, teamsLastFetch)
		if err == nil {
			log.Printf("vkteams: креды получены, TURN %s", strings.Join(creds.Addresses, ", "))
			return creds, nil
		}
		lastErr = err
		log.Printf("vkteams: попытка %d/%d не вышла: %v", attempt, teamsAttempts, err)
		if strings.Contains(strings.ToLower(err.Error()), "rate limit") {
			break
		}
	}
	return nil, lastErr
}

func teamsPost(url, contentType, body string, headers map[string]string) (map[string]interface{}, error) {
	req, err := fhttp.NewRequest("POST", url, bytes.NewReader([]byte(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", teamsUA)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Origin", "https://myteam.mail.ru")
	req.Header.Set("Referer", "https://myteam.mail.ru/")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := GetSessionClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var out map[string]interface{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("HTTP %d, ответ не JSON", resp.StatusCode)
	}
	return out, nil
}

func mintTeamsCreds() (*TURNCreds, error) {
	deviceID := uuid.NewString()
	now := func() string { return strconv.FormatInt(time.Now().Unix(), 10) }

	postJSON := func(step, path string, payload interface{}, headers map[string]string) (map[string]interface{}, error) {
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("vkteams %s: %w", step, err)
		}
		r, err := teamsPost(teamsBaseURL+path, "application/json", string(body), headers)
		if err != nil {
			return nil, fmt.Errorf("vkteams %s: %w", step, err)
		}
		return r, nil
	}
	postForm := func(step, url string, form neturl.Values) (map[string]interface{}, error) {
		r, err := teamsPost(url, "application/x-www-form-urlencoded", form.Encode(), nil)
		if err != nil {
			return nil, fmt.Errorf("vkteams %s: %w", step, err)
		}
		return r, nil
	}
	need := func(step string, resp map[string]interface{}, key string) (string, error) {
		if v, ok := teamsFind(resp, key).(string); ok && v != "" {
			return v, nil
		}
		return "", fmt.Errorf("vkteams %s: в ответе нет %s (%s)", step, key, teamsErrorSummary(resp))
	}

	// 1. Гость
	resp, err := postJSON("guest", "/rapi/auth/guest", map[string]interface{}{
		"reqId":  "78200-" + now(),
		"params": map[string]interface{}{"name": generateName(), "scopes": []string{"calls/probe"}},
	}, nil)
	if err != nil {
		return nil, err
	}
	guestToken, err := need("guest", resp, "token")
	if err != nil {
		return nil, err
	}
	sn, err := need("guest", resp, "sn")
	if err != nil {
		return nil, err
	}

	// 2. Сессия
	resp, err = postForm("startSession", teamsBaseURL+"/wim/aim/startSession", neturl.Values{
		"ts": {now()}, "a": {guestToken}, "userSn": {sn}, "k": {teamsWimKey},
		"view": {"online"}, "clientName": {"webVKTeams"}, "language": {"en-US"},
		"deviceId": {deviceID}, "sessionTimeout": {"2592000"},
		"assertCaps": {"094613584C7F11D18222444553540000,0946135C4C7F11D18222444553540000"},
		"events":     {"myInfo,presence,webrtcMsg"},
	})
	if err != nil {
		return nil, err
	}
	aimsid, err := need("startSession", resp, "aimsid")
	if err != nil {
		return nil, err
	}

	// 3. Токен платформы звонков
	resp, err = postJSON("getAuthToken", "/rapi/okcalls/getAuthToken", map[string]interface{}{
		"reqId": "10711-" + now(), "aimsid": aimsid,
	}, map[string]string{"X-Teams-Aimsid": aimsid})
	if err != nil {
		return nil, err
	}
	authToken, err := need("getAuthToken", resp, "token")
	if err != nil {
		return nil, err
	}

	// 4. Анонимный вход в OK Calls
	sessionData, _ := json.Marshal(map[string]interface{}{
		"version": 3, "device_id": deviceID, "client_version": "1.1",
		"client_type": "SDK_JS", "auth_token": authToken,
	})
	resp, err = postForm("anonymLogin", teamsOKURL, neturl.Values{
		"method": {"auth.anonymLogin"}, "application_key": {teamsAppKey},
		"format": {"JSON"}, "session_data": {string(sessionData)},
	})
	if err != nil {
		return nil, err
	}
	sessionKey, err := need("anonymLogin", resp, "session_key")
	if err != nil {
		return nil, err
	}

	// 5. Свой звонок
	resp, err = postForm("startConversation", teamsOKURL, neturl.Values{
		"method": {"vchat.startConversation"}, "application_key": {teamsAppKey},
		"format": {"JSON"}, "session_key": {sessionKey}, "anonymToken": {authToken},
		"conversationId": {uuid.NewString()}, "isVideo": {"false"},
		"protocolVersion": {"6"}, "createJoinLink": {"true"},
	})
	if err != nil {
		return nil, err
	}
	turn, ok := teamsFind(resp, "turn_server").(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("vkteams startConversation: нет turn_server (%s)", teamsErrorSummary(resp))
	}
	user, _ := turn["username"].(string)
	pass, _ := turn["credential"].(string)
	addrs := parseTURNAddressesFromResp(map[string]interface{}{"turn_server": turn})
	if user == "" || pass == "" || len(addrs) == 0 {
		return nil, fmt.Errorf("vkteams startConversation: неполный turn_server")
	}
	return &TURNCreds{Username: user, Password: pass, Address: addrs[0], Addresses: addrs}, nil
}

// teamsFind ищет первое непустое значение ключа на любой глубине.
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

// teamsErrorSummary - только коды и тексты ошибок, без токенов.
func teamsErrorSummary(resp map[string]interface{}) string {
	var parts []string
	for _, key := range []string{"error_code", "error_msg", "code", "statusCode", "statusText", "reason"} {
		switch v := teamsFind(resp, key).(type) {
		case string:
			parts = append(parts, key+"="+truncate(v, 120))
		case float64:
			parts = append(parts, key+"="+strconv.FormatInt(int64(v), 10))
		}
	}
	if len(parts) == 0 {
		return "без кода ошибки"
	}
	return strings.Join(parts, ", ")
}
