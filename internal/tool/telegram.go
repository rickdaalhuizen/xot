package tool

import (
	"context"
	"encoding/json"

	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/telegram"
	"github.com/rickdaalhuizen/xot/internal/vault"
)

func TelegramSend(db *store.DB, v *vault.Vault, baseURL string) Tool {
	return Tool{
		Name:        "telegram_send",
		Description: "Sends a text message to the owner's Telegram chat. It cannot message anyone else.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
		Effect:      SideEffecting,
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct{ Text string }
			if err := json.Unmarshal(args, &in); err != nil || in.Text == "" {
				return refused("the arguments do not match the schema")
			}
			bot, ok, err := telegram.Load(ctx, db, v, baseURL)
			if err != nil {
				return "", err
			}
			if !ok {
				return refused("Telegram is not set up: save the bot token and the chat id in Settings")
			}
			if err := bot.Send(ctx, in.Text); err != nil {
				return "", err
			}
			return "sent", nil
		},
	}
}
