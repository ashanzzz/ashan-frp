package service

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"ashan-frp/internal/domain"
	"ashan-frp/internal/integration/chmlfrp"
	"ashan-frp/internal/repository"
	"ashan-frp/internal/security"
)

// chmlfrpAccountProvider is the credential row that stores the QZhua account
// password + TOTP secret used for unattended re-authorization. It is separate
// from the "chmlfrp" row, which stores the issued token set.
const chmlfrpAccountProvider = "chmlfrp_account"

// loadChmlFrpAccount reads the stored account credentials, if any.
func LoadChmlFrpAccount(repo *repository.Repository, key []byte) *chmlfrp.AutoLoginCredentials {
	cred, err := repo.FindCredentialByProvider(chmlfrpAccountProvider)
	if err != nil || cred == nil || strings.TrimSpace(cred.EncryptedSecret) == "" {
		return nil
	}
	dec, err := security.Decrypt(cred.EncryptedSecret, key)
	if err != nil {
		slog.Warn("chmlfrp_account.decrypt_failed", "error", err)
		return nil
	}
	password, totp := chmlfrp.DecodeAccountSecret(dec)
	if strings.TrimSpace(cred.Identifier) == "" || password == "" {
		return nil
	}
	return &chmlfrp.AutoLoginCredentials{
		Username:   cred.Identifier,
		Password:   password,
		TOTPSecret: totp,
	}
}

// autoLoginChmlFrp runs the headless device flow (password + TOTP + consent) and
// persists the freshly issued token set into the "chmlfrp" credential row.
// Returns the new token data so callers can use it immediately.
func AutoLoginChmlFrp(repo *repository.Repository, key []byte) (*chmlfrp.OAuthTokenData, error) {
	account := LoadChmlFrpAccount(repo, key)
	if account == nil {
		return nil, fmt.Errorf("chmlfrp auto-login: account credentials are not configured")
	}

	resp, err := chmlfrp.NewOAuth2Manager().AutoAuthorize(*account, "", "")
	if err != nil {
		return nil, err
	}
	if resp.AccessToken == "" {
		return nil, fmt.Errorf("chmlfrp auto-login: empty access token")
	}

	expiresIn := resp.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 900
	}
	data := &chmlfrp.OAuthTokenData{
		AccessToken:  resp.AccessToken,
		RefreshToken: resp.RefreshToken,
		TokenType:    resp.TokenType,
		ExpiresIn:    expiresIn,
		ExpiresAt:    time.Now().Add(time.Duration(expiresIn) * time.Second),
		Scope:        resp.Scope,
	}

	// Keep the frpc user token from the previous row when present.
	cred, cErr := repo.FindCredentialByProvider("chmlfrp")
	if cErr != nil || cred == nil {
		cred = &domain.UpstreamCredential{ID: domain.NewID("cred"), Provider: "chmlfrp"}
	}
	if strings.TrimSpace(cred.EncryptedSecret) != "" {
		if dec, dErr := security.Decrypt(cred.EncryptedSecret, key); dErr == nil {
			if _, old, isOAuth := chmlfrp.ParseToken(dec); isOAuth && old != nil && old.UserToken != "" {
				data.UserToken = old.UserToken
			}
		}
	}
	if data.UserToken == "" {
		if uToken, uErr := chmlfrp.NewClient("token", data.AccessToken).GetUserInfo(); uErr == nil {
			data.UserToken = uToken
		}
	}

	payload, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	enc, err := security.Encrypt(payload, key)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	cred.EncryptedSecret = enc
	cred.UpdatedAt = now
	cred.LastVerifiedAt = &now
	cred.LastError = ""
	if err := repo.UpsertCredential(cred); err != nil {
		return nil, fmt.Errorf("chmlfrp auto-login: persist token: %w", err)
	}
	slog.Info("chmlfrp_account.auto_login_succeeded", "expires_at", data.ExpiresAt)
	return data, nil
}
