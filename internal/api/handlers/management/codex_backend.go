package management

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	codexAccountProvider   = "codex"
	chatGPTAccountIDHeader = "Chatgpt-Account-Id"
)

// chatGPTBackendOrigin is a variable so tests can point it at a local server.
var chatGPTBackendOrigin = "https://chatgpt.com"

// clientKeyHeaders and clientKeyQueryParams carry the proxy's own client key; chatgpt.com must not see it.
var (
	clientKeyHeaders     = []string{"X-Api-Key", "X-Goog-Api-Key"}
	clientKeyQueryParams = []string{"key", "auth_token"}
)

// CodexModels forwards Codex's model-list call (GET /backend-api/codex/models) to chatgpt.com
// as the pool's routed Codex account. Codex's other account calls go to chatgpt.com directly.
// The list is registered for routing before Codex receives it, so every model Codex shows routes.
// The caller authenticates first (client key or Codex's own login).
func (h *Handler) CodexModels(c *gin.Context) {
	if h == nil || h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	auth := h.codexAccountAuth(time.Now())
	if auth == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "no Codex account in the pool"})
		return
	}
	token, errToken := h.resolveTokenForAuth(c.Request.Context(), auth, "")
	if errToken != nil || token == "" {
		c.JSON(http.StatusBadGateway, gin.H{"error": "the pool's Codex account has no usable token"})
		return
	}
	origin, _ := url.Parse(chatGPTBackendOrigin)
	accountID := codexAccountID(auth)
	requestedAt := time.Now()
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(origin)
			r.Out.Header.Set("Authorization", "Bearer "+token)
			// Cookies would tie the client to the pool account's chatgpt.com session.
			r.Out.Header.Del("Cookie")
			for _, name := range clientKeyHeaders {
				r.Out.Header.Del(name)
			}
			if query := r.Out.URL.Query(); hasAnyKey(query, clientKeyQueryParams) {
				for _, name := range clientKeyQueryParams {
					query.Del(name)
				}
				r.Out.URL.RawQuery = query.Encode()
			}
			if accountID != "" {
				r.Out.Header.Set(chatGPTAccountIDHeader, accountID)
			} else {
				r.Out.Header.Del(chatGPTAccountIDHeader)
			}
		},
		Transport: helps.NewUtlsHTTPClient(c.Request.Context(), h.configSnapshot(), auth, 0).Transport,
		// A 401 here means the pool's credential failed, not Codex's login; Codex would
		// answer a 401 by refreshing its own login.
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			if resp.StatusCode == http.StatusUnauthorized {
				resp.StatusCode = http.StatusBadGateway
				resp.Status = http.StatusText(http.StatusBadGateway)
			}
			if resp.StatusCode == http.StatusOK {
				return publishCodexAccountModels(auth.ID, accountID, requestedAt, resp)
			}
			return nil
		},
		ErrorHandler: codexBackendError,
	}
	proxy.ServeHTTP(c.Writer, c.Request)
}

// publishCodexAccountModels registers the model list in resp for authID, then hands Codex the same bytes.
// A list that cannot be parsed still reaches Codex unchanged.
func publishCodexAccountModels(authID, accountID string, requestedAt time.Time, resp *http.Response) error {
	original := resp.Body
	raw, errRead := io.ReadAll(io.LimitReader(original, registry.MaxCodexAccountModelsBytes+1))
	if errRead != nil {
		_ = original.Close()
		return errRead
	}
	if len(raw) > registry.MaxCodexAccountModelsBytes {
		log.Warn("codex backend: model list exceeds the size limit; not registered")
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(raw), original), original}
		return nil
	}
	_ = original.Close()
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	decoded, errDecode := helps.DecodeResponseBody(io.NopCloser(bytes.NewReader(raw)), resp.Header)
	if errDecode != nil {
		log.WithError(errDecode).Warn("codex backend: model list not decodable; not registered")
		return nil
	}
	defer func() { _ = decoded.Close() }()
	body, errBody := io.ReadAll(io.LimitReader(decoded, registry.MaxCodexAccountModelsBytes))
	if errBody != nil {
		log.WithError(errBody).Warn("codex backend: model list not decodable; not registered")
		return nil
	}
	models, errParse := registry.ParseCodexAccountModels(body)
	if errParse != nil {
		log.WithError(errParse).Warn("codex backend: model list not parsed; not registered")
		return nil
	}
	clientVersion := ""
	if resp.Request != nil && resp.Request.URL != nil {
		clientVersion = resp.Request.URL.Query().Get("client_version")
	}
	registry.NoteCodexClientVersion(clientVersion)
	list := registry.CodexAccountModelList{Models: models, AccountID: accountID, ClientVersion: clientVersion, FetchedAt: requestedAt}
	if !registry.PublishCodexAccountModels(authID, list, true) {
		log.Debugf("codex backend: a newer model list is registered than client %q's; kept it", clientVersion)
	}
	return nil
}

// codexBackendError answers a failed forward. A client that hung up gets the client-closed status, not a gateway error.
func codexBackendError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil && clienterror.IsClientCancellation(0, err) {
		w.WriteHeader(clienterror.StatusClientClosedRequest)
		return
	}
	log.WithError(err).WithField("path", r.URL.Path).Warn("codex backend: chatgpt.com request failed")
	w.WriteHeader(http.StatusBadGateway)
}

// codexAccountAuth picks the ChatGPT-login Codex credential new requests route to,
// or the soonest to recover when the pool is spent.
func (h *Handler) codexAccountAuth(now time.Time) *coreauth.Auth {
	var group []*coreauth.Auth
	for _, auth := range h.authManager.List() {
		if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), codexAccountProvider) || auth.AuthKind() == coreauth.AuthKindAPIKey {
			continue
		}
		group = append(group, auth)
	}
	if len(group) == 0 {
		return nil
	}
	strategy := ""
	if cfg := h.configSnapshot(); cfg != nil {
		if normalized, ok := normalizeRoutingStrategy(strings.TrimSpace(cfg.Routing.Strategy)); ok {
			strategy = normalized
		}
	}
	return coreauth.AccountViewAuth(strategy, h.authManager.PreferredAuths()[codexAccountProvider], group, now)
}

func codexAccountID(auth *coreauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	id, _ := auth.Metadata["account_id"].(string)
	return strings.TrimSpace(id)
}

func hasAnyKey(values url.Values, keys []string) bool {
	for _, key := range keys {
		if values.Has(key) {
			return true
		}
	}
	return false
}
