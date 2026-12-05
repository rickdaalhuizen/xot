package telegram

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/vault"
)

const (
	CredentialName = "telegram"
	CredentialHost = "api.telegram.org"
	ChatSetting    = "telegram_chat_id"
)

// Load returns the bot named by the saved credential and chat id setting. The bool is false when either is not set yet.
func Load(ctx context.Context, db *store.DB, v *vault.Vault, baseURL string) (Bot, bool, error) {
	text, err := db.Setting(ctx, ChatSetting)
	if err != nil {
		return Bot{}, false, err
	}
	if text == "" {
		return Bot{}, false, nil
	}
	chatID, err := strconv.ParseInt(text, 10, 64)
	if err != nil || chatID == 0 {
		return Bot{}, false, fmt.Errorf("telegram: setting %s is not a chat id", ChatSetting)
	}
	var host string
	var nonce, ciphertext []byte
	err = db.Read.QueryRowContext(ctx, `SELECT allowed_host, nonce, ciphertext FROM credentials WHERE name = ?`, CredentialName).
		Scan(&host, &nonce, &ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return Bot{}, false, nil
	}
	if err != nil {
		return Bot{}, false, err
	}
	if host != CredentialHost {
		return Bot{}, false, fmt.Errorf("telegram: credential %s is bound to %s, want %s", CredentialName, host, CredentialHost)
	}
	token, err := v.Open(nonce, ciphertext)
	if err != nil {
		return Bot{}, false, err
	}
	return Bot{BaseURL: baseURL, Token: string(token), ChatID: chatID}, true, nil
}
