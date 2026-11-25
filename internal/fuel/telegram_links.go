package fuel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/fuel/accounts"
)

// ErrTelegramLinkTransactions rejects an adapter without command transactions.
var ErrTelegramLinkTransactions = errors.New("accounts Lifecycle lacks ExecuteTelegramCommand(ctx, updateID, userID, name, code, accountID, version) (string, error): link changes and command receipts need one transaction under user and account locks")

// The coordinator must replay receipts before checking expired codes or old links.
// It must retain receipts for at least 48 hours after queue completion.
type telegramCommandTransactions interface {
	ExecuteTelegramCommand(ctx context.Context, updateID, userID int64, name, code, accountID, version string) (string, error)
}

type accountTelegramLinks struct {
	lifecycle *accounts.Lifecycle
	commands  telegramCommandTransactions
}

// TelegramLinks uses the owner's atomic command receipts and link checks.
func (a *AccountHandler) TelegramLinks() (TelegramLinkStore, error) {
	return &accountTelegramLinks{lifecycle: a.lifecycle, commands: a.lifecycle}, nil
}

func (s *accountTelegramLinks) ResolveTelegramLink(ctx context.Context, userID int64) (TelegramLink, error) {
	account, version, err := s.lifecycle.LinkVersion(ctx, userID)
	if err != nil {
		return TelegramLink{}, err
	}
	// LinkVersion reads active bindings. The caller compares this identity
	// under its original account lock before committing.
	return TelegramLink{AccountID: account, Version: version}, nil
}

func (s *accountTelegramLinks) ExecuteTelegramCommand(ctx context.Context, command TelegramCommand) (string, error) {
	if s.commands == nil {
		return "", ErrTelegramLinkTransactions
	}
	return s.commands.ExecuteTelegramCommand(ctx, command.UpdateID, command.UserID, command.Name, command.Code, command.Link.AccountID, command.Link.Version)
}

// ProtocolPendingTelegram reads unfinished food jobs without taking the queue writer.
func (a *AccountHandler) ProtocolPendingTelegram(ctx context.Context, accountID string) (ProtocolCollection[ProtocolTelegramTurn], error) {
	out := protocolCollection([]ProtocolTelegramTurn{})
	queuePath := filepath.Join(a.cfg.AccountsRoot, "telegram-accounts.sqlite")
	if _, err := os.Stat(queuePath); errors.Is(err, os.ErrNotExist) && !a.cfg.TelegramEnabled {
		return out, nil
	} else if err != nil {
		return out, err
	}
	if _, err := accounts.AccountDir(a.cfg.AccountsRoot, accountID); err != nil {
		return out, err
	}
	svc, release, err := a.registry.Acquire(ctx, accountID)
	if err != nil {
		return out, err
	}
	defer release()
	s, ok := svc.(*Service)
	if !ok {
		return out, accounts.ErrInvalid
	}
	loc := time.UTC
	if targets, err := s.loadTargets(); err != nil {
		return out, err
	} else {
		loc = targets.loc
	}
	if doc, _, err := s.consumerGoals(ctx); err != nil {
		return out, err
	} else if doc != nil && doc.TZ != "" {
		loc, err = time.LoadLocation(doc.TZ)
		if err != nil {
			return out, err
		}
	}
	u := url.URL{Scheme: "file", Path: queuePath}
	u.RawQuery = "mode=ro"
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return out, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT job_key,messages,accepted_at,retry_at,attempts FROM telegram_jobs
 WHERE done=0 AND terminal_at=0 AND work_done=0 AND kind='food' AND coalesce(turn_mode,'food')='food' AND json_extract(principal,'$.account_id')=? ORDER BY id`, accountID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, accepted, retry string
		var raw []byte
		var attempts int
		if err := rows.Scan(&id, &raw, &accepted, &retry, &attempts); err != nil {
			return out, err
		}
		var messages []*tgMessage
		if err := json.Unmarshal(raw, &messages); err != nil {
			return out, err
		}
		at, err := time.Parse(time.RFC3339Nano, accepted)
		if err != nil {
			return out, err
		}
		effective := at
		text := []string{}
		for i, m := range messages {
			if m == nil {
				return out, accounts.ErrInvalid
			}
			if i == 0 && m.Date > 0 {
				effective = time.Unix(m.Date, 0)
			}
			if m.Text != "" {
				text = append(text, m.Text)
			}
			if m.Caption != "" {
				text = append(text, m.Caption)
			}
		}
		state := "accepted"
		if retry != "" || attempts > 0 {
			state = "retrying"
		}
		out.Items = append(out.Items, ProtocolTelegramTurn{EntryID: "telegram:" + id, MessageTime: at, EffectiveAt: effective, Date: effective.In(loc).Format("2006-01-02"), Text: strings.Join(text, "\n"), State: state, Outcome: "pending", Items: []ProtocolDuplicateItem{}})
	}
	return out, rows.Err()
}

// Read only turns admitted by this private chat under its current link.
func (s *Service) telegramActionTarget(ctx context.Context, p TelegramPrincipal, command string) (string, error) {
	u := url.URL{Scheme: "file", Path: s.o.StorePath}
	u.RawQuery = "mode=ro"
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return "", err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT r.outcome FROM turn_receipts r JOIN turns t ON t.id=r.turn_id
 WHERE json_extract(t.metadata,'$.audit.telegram_user_id')=? AND json_extract(t.metadata,'$.audit.link_version')=? ORDER BY r.rowid DESC`, p.UserID, p.LinkVersion)
	if err != nil {
		return "", err
	}
	var receipts []ProtocolReceipt
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			rows.Close()
			return "", err
		}
		var receipt ProtocolReceipt
		if err = json.Unmarshal(raw, &receipt); err != nil {
			rows.Close()
			return "", err
		}
		receipts = append(receipts, receipt)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", err
	}
	e, err := protocolTurnExecutor(s)
	if err != nil {
		return "", err
	}
	for _, receipt := range receipts {
		if command != "/undo" {
			if receipt.Confirm == nil {
				continue
			}
			pending, err := e.pending(ctx, receipt.Confirm.PendingID)
			if err != nil {
				return "", err
			}
			if pending == nil || pending.Consumed || !s.o.Now().Before(pending.ExpiresAt) {
				return "", nil
			}
			return pending.ID, nil
		}
		if receipt.RevertedTurnID != "" || len(receipt.RevertBindings) == 0 {
			continue
		}
		reverted, err := e.wasReverted(ctx, receipt.TurnID)
		if err != nil {
			return "", err
		}
		if reverted {
			continue
		}
		valid := true
		for _, binding := range receipt.RevertBindings {
			values, err := e.protocolRows(ctx, binding.Date)
			if err != nil {
				return "", err
			}
			if protocolGroupVersion(values, binding.ID) != binding.Version {
				valid = false
				break
			}
			var later int
			err = db.QueryRowContext(ctx, `SELECT count(*) FROM turn_receipts r,json_each(r.outcome,'$.revert_bindings') b WHERE json_extract(r.outcome,'$.reverted_turn_id') IS NOT NULL AND json_extract(b.value,'$.id')=? AND r.rowid>(SELECT rowid FROM turn_receipts WHERE turn_id=?)`, binding.ID, receipt.TurnID).Scan(&later)
			if err != nil {
				return "", err
			}
			if later > 0 {
				valid = false
				break
			}
		}
		if valid {
			return receipt.TurnID, nil
		}
	}
	return "", nil
}
