package fuel

import (
	"context"
	"database/sql"
	"errors"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
)

// ErrTelegramLinkTransactions keeps startup closed until the accounts API is atomic.
var ErrTelegramLinkTransactions = errors.New("accounts Lifecycle lacks ExecuteTelegramCommand(ctx, updateID, userID, name, code, accountID, version) (string, error): link changes and command receipts need one transaction under user and account locks")

// The coordinator must replay receipts before checking expired codes or old links.
// It must retain receipts for at least 48 hours after queue completion.
type telegramCommandTransactions interface {
	ExecuteTelegramCommand(ctx context.Context, updateID, userID int64, name, code, accountID, version string) (string, error)
}

type accountTelegramLinks struct {
	reads    *sql.DB
	commands telegramCommandTransactions
}

// TelegramLinks refuses an accounts implementation without atomic command receipts.
func (a *AccountHandler) TelegramLinks() (TelegramLinkStore, error) {
	commands, ok := any(a.lifecycle).(telegramCommandTransactions)
	if !ok {
		return nil, ErrTelegramLinkTransactions
	}
	return &accountTelegramLinks{reads: a.reads, commands: commands}, nil
}

func (s *accountTelegramLinks) ResolveTelegramLink(ctx context.Context, userID int64) (TelegramLink, error) {
	var link TelegramLink
	err := s.reads.QueryRowContext(ctx, `SELECT l.account_id, l.linked_at FROM telegram_links l
 JOIN accounts a ON a.id = l.account_id WHERE l.telegram_user_id = ? AND a.status = 'active'`, userID).Scan(&link.AccountID, &link.Version)
	if err != nil || link.Version == "" {
		return TelegramLink{}, accounts.ErrUnauthorized
	}
	return link, nil
}

func (s *accountTelegramLinks) ExecuteTelegramCommand(ctx context.Context, command TelegramCommand) (string, error) {
	if s.commands == nil {
		return "", ErrTelegramLinkTransactions
	}
	return s.commands.ExecuteTelegramCommand(ctx, command.UpdateID, command.UserID, command.Name, command.Code, command.Link.AccountID, command.Link.Version)
}
