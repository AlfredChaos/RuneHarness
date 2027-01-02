// 设备推送 token 注册端点（#44）：App 上报 Expo Push Token，tenant 来自
// Bearer token 鉴权；租户内 tenant+token 幂等。tenant 不从请求体取。

package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
)

const maxPushTokenLen = 512

func validPushToken(token string) bool {
	if token == "" || len(token) > maxPushTokenLen {
		return false
	}
	return !strings.ContainsAny(token, "\r\n\t ")
}

// handlePushRegister: POST /v1/push/device {platform, token} -> {"ok":true}
func (s *Server) handlePushRegister(w http.ResponseWriter, r *http.Request) {
	t, err := s.claims(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	if s.Push == nil {
		writeErr(w, 501, "push not available")
		return
	}
	var body struct {
		Platform string `json:"platform"`
		Token    string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "bad JSON: "+err.Error())
		return
	}
	token := strings.TrimSpace(body.Token)
	if !validPushToken(token) {
		writeErr(w, 400, "token is required")
		return
	}
	platform := strings.ToLower(strings.TrimSpace(body.Platform))
	if platform == "" {
		platform = "android"
	}
	if platform != "android" && platform != "ios" {
		writeErr(w, 400, "platform must be android or ios")
		return
	}
	if err := s.Push.UpsertPushDevice(r.Context(), t.TenantID, platform, token); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handlePushUnregister: DELETE /v1/push/device {token} 或 ?token= ->
// {"ok":true}（幂等：不存在的 token 也算成功）。
func (s *Server) handlePushUnregister(w http.ResponseWriter, r *http.Request) {
	t, err := s.claims(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	if s.Push == nil {
		writeErr(w, 501, "push not available")
		return
	}
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" && r.Body != nil {
		var body struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		token = strings.TrimSpace(body.Token)
	}
	if !validPushToken(token) {
		writeErr(w, 400, "token is required")
		return
	}
	if err := s.Push.DeletePushDevice(r.Context(), t.TenantID, token); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
