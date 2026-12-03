package copytrade

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"nofx/logger"
	"nofx/notifier"
	"nofx/store"
)

const binanceLoginProbeInterval = 15 * time.Minute
const binanceLoginTick = 30 * time.Second

// One server owns a database. Wakeups carry no business state: pending mail
// lives in SQLite and is rediscovered on startup and on each independent tick.
var binanceLoginMailWake = make(chan struct{}, 1)
var binanceAccountChecks singleflight.Group

func wakeBinanceLoginMail() {
	select {
	case binanceLoginMailWake <- struct{}{}:
	default:
	}
}

type BinanceLoginCheck struct {
	Status  string
	Message string
	UserID  string
}

type binanceAccountProbe func(*store.BinanceCredentials) (string, error)

func probeBinanceAccount(c *store.BinanceCredentials) (string, error) {
	p := NewBinanceProvider(c.P20T, c.CSRFToken)
	if err := p.ValidateCredentials(); err != nil {
		return "", err
	}
	return p.FetchedBinanceUserID(), nil
}

func CheckBinanceLogin(st *store.Store, label string) (BinanceLoginCheck, error) {
	return checkBinanceLogin(st, label, probeBinanceAccount)
}

func checkBinanceLogin(st *store.Store, label string, probe binanceAccountProbe) (BinanceLoginCheck, error) {
	c, err := st.BinanceCreds().Get(label)
	if err != nil {
		return BinanceLoginCheck{}, err
	}
	if c == nil {
		return BinanceLoginCheck{Status: store.BinanceCredsStatusUnknown, Message: "credentials not configured"}, nil
	}
	return checkBinanceRevision(st, c, probe)
}

func SaveBinanceLogin(st *store.Store, label, p20t, csrf string) (*store.BinanceCredentials, error) {
	c, err := st.BinanceCreds().Save(label, p20t, csrf)
	if err != nil {
		return nil, err
	}
	if _, err = checkBinanceRevision(st, c, probeBinanceAccount); err != nil {
		return nil, err
	}
	current, err := st.BinanceCreds().Get(label)
	if err != nil {
		return nil, err
	}
	if current == nil || current.Revision != c.Revision {
		return nil, store.ErrBinanceObservationSuperseded
	}
	return current, nil
}

func checkBinanceRevision(st *store.Store, c *store.BinanceCredentials, probe binanceAccountProbe) (BinanceLoginCheck, error) {
	value, err, _ := binanceAccountChecks.Do(fmt.Sprintf("%p/%s", st, c.Revision), func() (interface{}, error) {
		started := time.Now()
		uid, err := probe(c)
		result := BinanceLoginCheck{Status: store.BinanceCredsStatusValid, UserID: uid}
		switch {
		case errors.Is(err, ErrBinanceCredentialsExpired):
			result.Status, result.Message = store.BinanceCredsStatusExpired, ErrBinanceCredentialsExpired.Error()
		case err != nil:
			// Upstream error bodies may contain private account fields.
			result.Status, result.Message = store.BinanceCredsStatusError, "账号校验暂时失败"
			var httpErr *BinanceHTTPError
			var cooldown *SmartMoneyBackoffError
			if errors.As(err, &httpErr) {
				result.Message = fmt.Sprintf("账号校验失败（HTTP %d）", httpErr.StatusCode)
			}
			if errors.As(err, &cooldown) {
				result.Message = "币安限流冷却中，稍后重试"
			}
		}
		if err := st.BinanceCreds().ObserveLogin(c.Label, c.Revision, result.Status, result.Message, result.UserID, "", "", started); err != nil {
			return nil, err
		}
		wakeBinanceLoginMail()
		return result, nil
	})
	if err != nil {
		return BinanceLoginCheck{}, err
	}
	return value.(BinanceLoginCheck), nil
}

type runtimeLoginFailure struct {
	sharedBinanceAuthFailure
	traderID, leaderID string
}

type failureKey struct {
	st       *store.Store
	revision string
}

var runtimeFailureQueue = struct {
	sync.Mutex
	latest map[failureKey]runtimeLoginFailure
}{latest: make(map[failureKey]runtimeLoginFailure)}

// Coalesce bursts per revision without waiting for the database on the signal
// goroutine. Keep a newer observation that arrives while the worker is busy.
func queueBinanceLoginFailure(st *store.Store, f sharedBinanceAuthFailure, traderID, leaderID string) {
	key := failureKey{st, f.revision}
	runtimeFailureQueue.Lock()
	previous, running := runtimeFailureQueue.latest[key]
	if !running || f.startedAt.After(previous.startedAt) {
		runtimeFailureQueue.latest[key] = runtimeLoginFailure{f, traderID, leaderID}
	}
	runtimeFailureQueue.Unlock()
	if running {
		return
	}
	go func() {
		delays := [...]time.Duration{time.Second, 5 * time.Second, 15 * time.Second}
		retries := 0
		for {
			runtimeFailureQueue.Lock()
			job := runtimeFailureQueue.latest[key]
			runtimeFailureQueue.Unlock()
			err := st.BinanceCreds().ObserveLogin(job.label, job.revision, store.BinanceCredsStatusExpired, ErrBinanceCredentialsExpired.Error(), "", job.traderID, job.leaderID, job.startedAt)
			if err == nil {
				wakeBinanceLoginMail()
			} else if !errors.Is(err, store.ErrBinanceObservationSuperseded) {
				logger.Warnf("Binance login observation failed | label=%s err=%v", job.label, err)
				if retries < len(delays) {
					time.Sleep(delays[retries])
					retries++
					continue
				}
			}
			runtimeFailureQueue.Lock()
			done := !runtimeFailureQueue.latest[key].startedAt.After(job.startedAt)
			if done {
				delete(runtimeFailureQueue.latest, key)
			}
			runtimeFailureQueue.Unlock()
			if done {
				return
			}
		}
	}()
}

// The probe only calls get-user-base-info; neither the list of configured
// traders nor the Binance account's list of leaders drives HTTP fan-out.
func pollBinanceLogins(st *store.Store, last map[string]time.Time, now time.Time, probe binanceAccountProbe) {
	credentials, err := st.BinanceCreds().List()
	if err != nil {
		logger.Warnf("Binance login schedule: %v", err)
		return
	}
	for _, c := range credentials {
		needed, err := st.BinanceCreds().NeedsLoginProbe(c.Label)
		if err != nil {
			logger.Warnf("Binance login schedule: %v", err)
			continue
		}
		if !needed {
			delete(last, c.Label)
			continue
		}
		if now.Sub(last[c.Label]) < binanceLoginProbeInterval {
			continue
		}
		last[c.Label] = now
		if _, err := checkBinanceLogin(st, c.Label, probe); err != nil && !errors.Is(err, store.ErrBinanceObservationSuperseded) {
			logger.Warnf("Binance account probe | label=%s err=%v", c.Label, err)
		}
	}
}

func StartBinanceLoginMonitor(st *store.Store) func() {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(binanceLoginTick)
		defer ticker.Stop()
		last := make(map[string]time.Time)
		for {
			pollBinanceLogins(st, last, time.Now(), probeBinanceAccount)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(binanceLoginTick)
		defer ticker.Stop()
		for {
			deliverBinanceLoginMail(ctx, st)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-binanceLoginMailWake:
			}
		}
	}()
	return func() { cancel(); wg.Wait() }
}

func deliverBinanceLoginMail(ctx context.Context, st *store.Store) {
	incidents, err := st.CopyTrade().ClaimBinanceLoginMail(ctx, time.Now())
	if err != nil {
		if ctx.Err() == nil {
			logger.Warnf("Binance login mail claim: %v", err)
		}
		return
	}
	for _, i := range incidents {
		kind, event, title := store.SourceIncidentMailFrozen, "first", "Binance 跟单凭证已失效"
		body := "币安曾拒绝此共享凭证。请查看 Binance 凭证窗口的最近校验结果；如果仍未恢复，请更新凭证。"
		if i.MailKind == store.SourceIncidentMailRecovered {
			kind, event, title = store.SourceIncidentMailRecovered, "recovered", "Binance 跟单凭证已恢复"
			body = "币安账号校验成功。各领航员的持仓数据状态由跟单引擎独立判断。"
		} else if i.FrozenMailSentCount > 0 {
			event, title = "reminder", "Binance 跟单凭证仍未恢复提醒"
		}
		key := fmt.Sprintf("binance-login/%d/%s/%d", i.ID, kind, i.FrozenMailSentCount)
		label := i.BinanceLoginLabel()
		if label == DefaultBinanceCredentialsLabel {
			lookup, cancel := context.WithTimeout(ctx, sourceIncidentNotificationDBTimeout)
			ids, err := st.CopyTrade().ListEnabledTraderIDsByProviderContext(lookup, string(ProviderBinance))
			if err == nil && len(ids) > 0 {
				names, _ := st.Trader().ResolveDisplayNamesContext(lookup, ids)
				body += "\n\n已启用此数据源的跟单配置："
				for _, id := range ids {
					name := names[id]
					if name != "" {
						body += "\n  " + name + " (" + id + ")"
					} else {
						body += "\n  " + id
					}
				}
			}
			cancel()
		}
		var relevanceErr error // BeforeSend and its cancellation callback run on the same worker.
		notifier.Notify(notifier.Alert{
			Category: "copy_trade", Title: title, Body: body, RateKey: key, DedupKey: key + "/" + i.MailClaim,
			Fields: map[string]string{"IncidentID": fmt.Sprint(i.ID), "Label": label, "Event": event, "OpenedUTC": i.OpenedAt.UTC().Format(time.RFC3339)},
			BeforeSend: func() bool {
				check, cancel := context.WithTimeout(context.Background(), sourceIncidentNotificationDBTimeout)
				defer cancel()
				current, err := st.CopyTrade().BinanceLoginMailCurrent(check, i)
				relevanceErr = err
				if err != nil {
					logger.Warnf("Binance login mail relevance | incident=%d err=%v", i.ID, err)
				}
				return err == nil && current
			},
			StatusHook: func(status notifier.DeliveryStatus, deliveryErr error) {
				savedStatus := string(status)
				// A relevance lookup can time out. Leave a live claim retryable;
				// a genuinely retired/superseded incident is filtered by the store.
				if status == notifier.DeliveryCanceled && relevanceErr != nil {
					savedStatus = string(notifier.DeliveryFailed)
				}
				msg := ""
				if deliveryErr != nil {
					msg = "SMTP delivery unsuccessful"
				}
				at := time.Now().UTC()
				write, cancel := context.WithTimeout(context.Background(), sourceIncidentNotificationDBTimeout)
				defer cancel()
				if err := st.CopyTrade().MarkBinanceLoginMail(write, i, kind, savedStatus, msg, at, sourceIncidentMailPolicy()); err != nil {
					logger.Warnf("Binance login mail audit | incident=%d err=%v", i.ID, err)
				}
				logger.Infof("Binance login mail | utc=%s incident=%d label=%s event=%s delivery=%s", at.Format(time.RFC3339Nano), i.ID, label, event, status)
			},
		})
	}
}
