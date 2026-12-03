package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const binanceLoginPrefix = "binance:web-login:"
const legacyBinanceCredentialScope = "binance:web-credential:default"
const BinanceRateLimitScope = "binance:web-rate-limit:default"

var ErrBinanceObservationSuperseded = errors.New("Binance credential changed or a newer observation was recorded")

// Retire the historical mixed incident only after the current account has been
// checked. Keep its members, cause, delivery evidence and count for audit.
func retireBinanceLoginIncidents(tx *sql.Tx, label string, deleted bool) error {
	keys := []string{}
	if label == BinanceCredsLabelDefault {
		keys = append(keys, legacyBinanceCredentialScope)
	}
	if deleted {
		keys = append(keys, binanceLoginPrefix+label)
	}
	for _, key := range keys {
		_, err := tx.Exec(`UPDATE copy_trade_source_incidents SET status='CLOSED',closed_at=COALESCE(closed_at,CURRENT_TIMESTAMP),
			mail_claim='',frozen_mail_status=CASE WHEN frozen_mail_sent_count>0 THEN 'SENT' ELSE 'CANCELLED' END,
			frozen_mail_next_attempt_at=NULL,recovery_mail_status='CANCELLED',recovery_mail_next_attempt_at=NULL
			WHERE scope_key=? AND (status!='CLOSED' OR frozen_mail_status IN ('PENDING','CLAIMED','QUEUED','FAILED') OR recovery_mail_status IN ('PENDING','CLAIMED','QUEUED','FAILED'))`, key)
		if err != nil {
			return err
		}
	}
	return nil
}

// ObserveLogin commits display state and the pending mail in one transaction.
// Revision identifies a specific save (including delete/recreate with identical
// secrets). StartedAt orders overlapping requests within that revision.
func (s *BinanceCredentialsStore) ObserveLogin(label, revision, status, message, userID, traderID, leaderID string, startedAt time.Time) error {
	if startedAt.IsZero() || revision == "" {
		return fmt.Errorf("missing Binance observation identity")
	}
	if status != BinanceCredsStatusValid && status != BinanceCredsStatusExpired && status != BinanceCredsStatusError {
		return fmt.Errorf("invalid Binance login observation")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE binance_credentials SET
		last_status=CASE WHEN ?='error' AND last_status IN ('expired','valid') THEN last_status ELSE ? END,
		upgrade_probe=CASE WHEN ?='error' THEN upgrade_probe ELSE 0 END,
		last_error=?,binance_user_id=COALESCE(NULLIF(?,''),binance_user_id),
		last_validated_at=?,observed_ns=?,updated_at=?
		WHERE label=? AND revision=? AND observed_ns<?`, status, status, status, message, userID, startedAt.UnixMilli(), startedAt.UnixNano(), time.Now().UnixMilli(), label, revision, startedAt.UnixNano())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrBinanceObservationSuperseded
	}
	if status != BinanceCredsStatusError {
		if err := retireBinanceLoginIncidents(tx, label, false); err != nil {
			return err
		}
		_, _, err = recordSourceIncidentTx(context.Background(), tx, SourceIncidentObservation{
			ScopeKey: binanceLoginPrefix + label, ScopeKind: SourceIncidentScopeCredential,
			Failed: status == BinanceCredsStatusExpired, Healthy: status == BinanceCredsStatusValid,
			Cause: SourceHealthAuthFailed, Error: message, ObservedAt: startedAt.UTC(), TraderID: traderID, LeaderID: leaderID,
		}, true)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.cache, label)
	s.mu.Unlock()
	return nil
}

// A failed startup can leave an open login incident without a running trader.
func (s *BinanceCredentialsStore) NeedsLoginProbe(label string) (bool, error) {
	var needed bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM binance_credentials WHERE label=?) AND
		(EXISTS(SELECT 1 FROM binance_credentials WHERE label=? AND upgrade_probe=1) OR EXISTS(SELECT 1 FROM copy_trade_source_incidents WHERE status!='CLOSED' AND
			(scope_key=? OR (?='default' AND scope_key=?))) OR
		(?='default' AND EXISTS(SELECT 1 FROM copy_trade_configs c JOIN traders t ON t.id=c.trader_id
			WHERE c.provider_type='binance' AND c.enabled=1 AND t.is_running=1 AND t.decision_mode='copy_trade')))`,
		label, label, binanceLoginPrefix+label, label, legacyBinanceCredentialScope, label).Scan(&needed)
	return needed, err
}

func (s *CopyTradeStore) ClaimBinanceLoginMail(ctx context.Context, now time.Time) ([]CopyTradeSourceIncident, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT `+sourceIncidentSelect+` FROM copy_trade_source_incidents WHERE scope_key GLOB 'binance:web-login:*'
		AND (status='OPEN' OR (status='CLOSED' AND (recovery_mail_status IN ('PENDING','CLAIMED','QUEUED','FAILED')
			OR (frozen_mail_sent_count=0 AND frozen_mail_status IN ('PENDING','CLAIMED','QUEUED','FAILED'))))) ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var candidates []*CopyTradeSourceIncident
	for rows.Next() {
		incident, err := scanSourceIncident(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, incident)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	var claimed []CopyTradeSourceIncident
	for _, incident := range candidates {
		kind, err := claimSourceIncidentMailTx(ctx, tx, incident, now)
		if err != nil {
			return nil, err
		}
		if kind == "" {
			continue
		}
		if err := tx.QueryRowContext(ctx, "SELECT mail_claim FROM copy_trade_source_incidents WHERE id=?", incident.ID).Scan(&incident.MailClaim); err != nil {
			return nil, err
		}
		incident.MailKind = kind
		claimed = append(claimed, *incident)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
}

func (i CopyTradeSourceIncident) BinanceLoginLabel() string {
	return strings.TrimPrefix(i.ScopeKey, binanceLoginPrefix)
}

func (s *CopyTradeStore) BinanceLoginMailCurrent(ctx context.Context, i CopyTradeSourceIncident) (bool, error) {
	var current bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM copy_trade_source_incidents i WHERE i.id=? AND i.mail_claim=? AND (? OR (i.status=?
		AND NOT EXISTS(SELECT 1 FROM copy_trade_source_incidents newer WHERE newer.scope_key=i.scope_key AND newer.id>i.id))))`, i.ID, i.MailClaim, i.MailKind == SourceIncidentMailFrozen && i.FrozenMailSentCount == 0, i.Status).Scan(&current)
	return current, err
}

func (s *CopyTradeStore) MarkBinanceLoginMail(ctx context.Context, i CopyTradeSourceIncident, kind, delivery, message string, at time.Time, policy SourceIncidentMailPolicy) error {
	return s.markSourceMail(ctx, i.ID, kind, delivery, message, at, policy, i.MailClaim)
}
