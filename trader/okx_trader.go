package trader

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"nofx/logger"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// okxBaseURL is a variable (not const) so tests can point the trader at a
// local httptest server; production code never mutates it.
var okxBaseURL = "https://www.okx.com"

// OKX API endpoints
const (
	okxAccountPath       = "/api/v5/account/balance"
	okxAccountConfigPath = "/api/v5/account/config"
	okxPositionPath      = "/api/v5/account/positions"
	okxOrderPath         = "/api/v5/trade/order"
	okxLeveragePath      = "/api/v5/account/set-leverage"
	okxTickerPath        = "/api/v5/market/ticker"
	okxInstrumentsPath   = "/api/v5/public/instruments"
	okxCancelOrderPath   = "/api/v5/trade/cancel-order"
	okxPendingOrdersPath = "/api/v5/trade/orders-pending"
	okxAlgoOrderPath     = "/api/v5/trade/order-algo"
	okxCancelAlgoPath    = "/api/v5/trade/cancel-algos"
	okxAlgoPendingPath   = "/api/v5/trade/orders-algo-pending"
	okxAlgoHistoryPath   = "/api/v5/trade/orders-algo-history"
	okxAmendAlgoPath     = "/api/v5/trade/amend-algos"
	okxPositionModePath  = "/api/v5/account/set-position-mode"
	okxFillsHistoryPath  = "/api/v5/trade/fills-history"
	okxMarkPricePath     = "/api/v5/public/mark-price"
	okxMarkHistoryPath   = "/api/v5/market/history-mark-price-candles"
)

// GetPendingOrdersFresh returns both regular and conditional pending orders.
// Both endpoints must succeed: an empty result from one endpoint cannot prove
// the account is order-free when the other query failed.
func (t *OKXTrader) GetPendingOrdersFresh() ([]PendingOrderSnapshot, error) {
	type pendingOrder struct {
		OrdID       string `json:"ordId"`
		AlgoID      string `json:"algoId"`
		InstID      string `json:"instId"`
		State       string `json:"state"`
		OrdType     string `json:"ordType"`
		SlTriggerPx string `json:"slTriggerPx"`
		TpTriggerPx string `json:"tpTriggerPx"`
	}
	queries := []struct {
		path       string
		protective bool
	}{
		{okxPendingOrdersPath + "?instType=SWAP", false},
		{okxAlgoPendingPath + "?ordType=conditional&instType=SWAP", true},
	}
	var snapshots []PendingOrderSnapshot
	for _, query := range queries {
		data, err := t.doRequest("GET", query.path, nil)
		if err != nil {
			return nil, fmt.Errorf("query OKX pending orders %s: %w", query.path, err)
		}
		var rows []pendingOrder
		if err = json.Unmarshal(data, &rows); err != nil {
			return nil, fmt.Errorf("parse OKX pending orders %s: %w", query.path, err)
		}
		for _, row := range rows {
			id := row.OrdID
			if id == "" {
				id = row.AlgoID
			}
			protective := query.protective || row.SlTriggerPx != "" || row.TpTriggerPx != ""
			snapshots = append(snapshots, PendingOrderSnapshot{
				ID: id, Symbol: t.convertSymbolBack(row.InstID),
				Status: row.State, Protective: protective,
			})
		}
	}
	return snapshots, nil
}

// GetMarkPriceObservation reads the dedicated execution mark endpoint with
// venue time; last-trade quotes must never substitute for fixed-stop triggers.
func (t *OKXTrader) GetMarkPriceObservation(symbol string) (MarkPriceObservation, error) {
	instID := t.convertSymbol(symbol)
	if strings.TrimSpace(instID) == "" {
		return MarkPriceObservation{}, fmt.Errorf("empty OKX mark-price instrument")
	}
	data, err := t.doRequest("GET", fmt.Sprintf("%s?instType=SWAP&instId=%s", okxMarkPricePath, instID), nil)
	if err != nil {
		return MarkPriceObservation{}, fmt.Errorf("query OKX mark price: %w", err)
	}
	var rows []struct {
		InstrumentID string `json:"instId"`
		MarkPrice    string `json:"markPx"`
		Timestamp    string `json:"ts"`
	}
	if err = json.Unmarshal(data, &rows); err != nil {
		return MarkPriceObservation{}, fmt.Errorf("parse OKX mark price: %w", err)
	}
	for _, row := range rows {
		if !strings.EqualFold(row.InstrumentID, instID) {
			continue
		}
		price, parseErr := strconv.ParseFloat(row.MarkPrice, 64)
		if parseErr != nil || price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
			return MarkPriceObservation{}, fmt.Errorf("invalid OKX mark price for %s", instID)
		}
		ms, _ := strconv.ParseInt(row.Timestamp, 10, 64)
		return MarkPriceObservation{Price: price, ObservedAt: time.UnixMilli(ms), Source: "okx_mark_endpoint"}, nil
	}
	return MarkPriceObservation{}, fmt.Errorf("OKX mark price not found for %s", instID)
}

// GetMarkPriceHistory returns completed one-minute OKX mark candles for
// Copy Guard shadow gap repair. OKX pages newest-first, so the result is sorted
// and de-duplicated before it crosses the adapter boundary.
func (t *OKXTrader) GetMarkPriceHistory(symbol string, from, to time.Time) ([]MarkPriceCandle, error) {
	if strings.TrimSpace(symbol) == "" || from.IsZero() || to.IsZero() || !from.Before(to) {
		return nil, fmt.Errorf("invalid OKX mark-price history range")
	}
	cursorEnd := to.UTC()
	seen := make(map[int64]struct{})
	result := make([]MarkPriceCandle, 0)
	for page := 0; cursorEnd.After(from); page++ {
		if page >= 1000 {
			return nil, fmt.Errorf("OKX mark-price history exceeded 1000 pages")
		}
		path := fmt.Sprintf("%s?instId=%s&bar=1m&after=%d&limit=100", okxMarkHistoryPath, t.convertSymbol(symbol), cursorEnd.UnixMilli())
		data, err := t.doRequest("GET", path, nil)
		if err != nil {
			return nil, fmt.Errorf("query OKX mark-price history: %w", err)
		}
		var rows [][]string
		if err = json.Unmarshal(data, &rows); err != nil {
			return nil, fmt.Errorf("parse OKX mark-price history: %w", err)
		}
		if len(rows) == 0 {
			break
		}
		oldest := cursorEnd
		for _, row := range rows {
			if len(row) < 6 {
				return nil, fmt.Errorf("invalid OKX mark-price candle")
			}
			// OKX explicitly labels an unfinished candle with confirm=0. It
			// cannot repair a historical evidence gap because its high/low may
			// still change after we persist the checkpoint.
			if row[5] != "1" {
				continue
			}
			millis, timeErr := strconv.ParseInt(row[0], 10, 64)
			high, highErr := strconv.ParseFloat(row[2], 64)
			low, lowErr := strconv.ParseFloat(row[3], 64)
			closePrice, closeErr := strconv.ParseFloat(row[4], 64)
			if timeErr != nil || highErr != nil || lowErr != nil || closeErr != nil || high <= 0 || low <= 0 || closePrice <= 0 || low > high {
				return nil, fmt.Errorf("invalid OKX mark-price candle values")
			}
			openAt := time.UnixMilli(millis).UTC()
			closeAt := openAt.Add(time.Minute)
			if openAt.Before(oldest) {
				oldest = openAt
			}
			// Include the first candle when the requested resume timestamp lies
			// inside it. The consumer clamps OpenTime to the exact resume point;
			// dropping this overlap would manufacture up to 59 seconds of gap on
			// every restart.
			if !closeAt.After(from) || closeAt.After(to) {
				continue
			}
			if _, duplicate := seen[millis]; duplicate {
				continue
			}
			seen[millis] = struct{}{}
			result = append(result, MarkPriceCandle{OpenTime: openAt, CloseTime: closeAt, High: high, Low: low, Close: closePrice})
		}
		if !oldest.Before(cursorEnd) {
			break
		}
		cursorEnd = oldest
		if len(rows) < 100 || !cursorEnd.After(from) {
			break
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].OpenTime.Before(result[j].OpenTime) })
	return result, nil
}

// GetTradesForSymbol reads immutable OKX fill rows and paginates the complete
// requested window. tradeId (or billId fallback) is stable per fill, unlike
// positions-history posId whose quantities and PnL are cumulative.
func (t *OKXTrader) GetTradesForSymbol(symbol string, startTime time.Time, limit int) ([]TradeRecord, error) {
	return t.getTradesForSymbolWindow(symbol, startTime, time.Now(), limit)
}

func (t *OKXTrader) getTradesForSymbolWindow(symbol string, startTime, endTime time.Time, limit int) ([]TradeRecord, error) {
	pageSize := limit
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 100
	}
	if startTime.IsZero() || startTime.Before(time.Now().Add(-90*24*time.Hour)) {
		startTime = time.Now().Add(-90 * 24 * time.Hour)
	}
	after := ""
	seenCursor := make(map[string]struct{})
	seenFill := make(map[string]string)
	trades := make([]TradeRecord, 0)

	for page := 0; ; page++ {
		if page >= 1000 {
			return nil, fmt.Errorf("OKX fills history exceeded 1000 pages")
		}
		path := fmt.Sprintf("%s?instType=SWAP&instId=%s&begin=%d&end=%d&limit=%d",
			okxFillsHistoryPath, t.convertSymbol(symbol), startTime.UnixMilli(), endTime.UnixMilli(), pageSize)
		if after != "" {
			path += "&after=" + after
		}
		data, err := t.doRequest("GET", path, nil)
		if err != nil {
			return nil, fmt.Errorf("query OKX fills history page %d: %w", page+1, err)
		}
		var rows []struct {
			BillID   string `json:"billId"`
			TradeID  string `json:"tradeId"`
			OrdID    string `json:"ordId"`
			InstID   string `json:"instId"`
			Side     string `json:"side"`
			PosSide  string `json:"posSide"`
			FillSz   string `json:"fillSz"`
			FillPx   string `json:"fillPx"`
			FillPnl  string `json:"fillPnl"`
			Fee      string `json:"fee"`
			FillTime string `json:"fillTime"`
			Ts       string `json:"ts"`
		}
		if err = json.Unmarshal(data, &rows); err != nil {
			return nil, fmt.Errorf("parse OKX fills history page %d: %w", page+1, err)
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			fillID := strings.TrimSpace(row.TradeID)
			if fillID != "" {
				// OKX tradeId is unique only within an instrument. The local
				// accounting ledger is account-wide, so include instId.
				fillID = "trade:" + row.InstID + ":" + fillID
			} else if billID := strings.TrimSpace(row.BillID); billID != "" {
				fillID = "bill:" + billID
			}
			if fillID == "" {
				return nil, fmt.Errorf("OKX fill is missing tradeId and billId")
			}
			// Pages may overlap; an immutable identity may repeat only with the
			// same evidence. Do not silently discard a conflicting second row.
			evidence, _ := json.Marshal(row)
			if previous, exists := seenFill[fillID]; exists {
				if previous != string(evidence) {
					return nil, fmt.Errorf("conflicting OKX fill identity %s", fillID)
				}
				continue
			}
			contracts, parseErr := strconv.ParseFloat(row.FillSz, 64)
			if parseErr != nil {
				return nil, fmt.Errorf("parse OKX fill size %q: %w", row.FillSz, parseErr)
			}
			price, parseErr := strconv.ParseFloat(row.FillPx, 64)
			if parseErr != nil {
				return nil, fmt.Errorf("parse OKX fill price %q: %w", row.FillPx, parseErr)
			}
			pnl, parseErr := strconv.ParseFloat(row.FillPnl, 64)
			if parseErr != nil && strings.TrimSpace(row.FillPnl) != "" {
				return nil, fmt.Errorf("parse OKX fill PnL %q: %w", row.FillPnl, parseErr)
			}
			fee, parseErr := strconv.ParseFloat(row.Fee, 64)
			if parseErr != nil && strings.TrimSpace(row.Fee) != "" {
				return nil, fmt.Errorf("parse OKX fill fee %q: %w", row.Fee, parseErr)
			}
			baseQuantity, quantityErr := t.okxContractsToBaseQuantity(symbol, math.Abs(contracts))
			if quantityErr != nil {
				return nil, quantityErr
			}
			timeText := row.FillTime
			if timeText == "" {
				timeText = row.Ts
			}
			fillMillis, parseErr := strconv.ParseInt(timeText, 10, 64)
			if parseErr != nil {
				return nil, fmt.Errorf("parse OKX fill time %q: %w", timeText, parseErr)
			}
			var recordTime time.Time
			if row.Ts != "" {
				recordMillis, recordErr := strconv.ParseInt(row.Ts, 10, 64)
				if recordErr != nil {
					return nil, fmt.Errorf("parse OKX fill record time: %w", recordErr)
				}
				recordTime = time.UnixMilli(recordMillis)
			}
			seenFill[fillID] = string(evidence)
			trades = append(trades, TradeRecord{
				TradeID: fillID, OrderID: row.OrdID,
				Symbol: t.convertSymbolBack(row.InstID),
				Side:   strings.ToUpper(row.Side), PositionSide: strings.ToUpper(row.PosSide),
				Price: price, Quantity: baseQuantity, RealizedPnL: pnl,
				Fee: math.Abs(fee), Time: time.UnixMilli(fillMillis), RecordTime: recordTime,
			})
		}
		if len(rows) < pageSize {
			break
		}
		next := strings.TrimSpace(rows[len(rows)-1].BillID)
		if next == "" {
			return nil, fmt.Errorf("OKX fills history pagination cursor is missing")
		}
		if _, exists := seenCursor[next]; exists {
			return nil, fmt.Errorf("OKX fills history pagination cursor repeated: %s", next)
		}
		seenCursor[next] = struct{}{}
		after = next
	}
	sort.Slice(trades, func(i, j int) bool { return trades[i].Time.Before(trades[j].Time) })
	return trades, nil
}

func normalizeOKXTriggerType(v string) string {
	switch strings.ToLower(v) {
	case "mark":
		return "mark"
	case "index":
		return "index"
	default:
		return "last"
	}
}

func (t *OKXTrader) PlaceProtectiveStop(req ProtectiveStopRequest) (*ProtectiveStopOrder, error) {
	inst, err := t.getInstrument(req.Symbol)
	if err != nil {
		return nil, err
	}
	sz, err := t.formatSizeExact(req.Quantity/inst.CtVal, inst)
	if err != nil {
		return nil, err
	}
	side, posSide := "sell", "long"
	if strings.EqualFold(req.PositionSide, "short") {
		side, posSide = "buy", "short"
	}
	mode := req.MarginMode
	if mode == "" {
		mode = t.getMgnMode()
	}
	clientID := req.ClientID
	if clientID == "" {
		clientID = genOkxClOrdID()
	}
	body := map[string]interface{}{"instId": t.convertSymbol(req.Symbol), "tdMode": mode, "side": side, "posSide": posSide, "ordType": "conditional", "sz": sz, "slTriggerPx": QuantizeAndFormatPrice(req.TriggerPrice, inst.TickSz, protectiveStopRoundsDown(req.PositionSide)), "slTriggerPxType": normalizeOKXTriggerType(req.TriggerType), "slOrdPx": "-1", "algoClOrdId": clientID, "tag": okxTag}
	data, err := t.doRequest("POST", okxAlgoOrderPath, body)
	if err != nil {
		return nil, err
	}
	var out []struct {
		AlgoID      string `json:"algoId"`
		AlgoClOrdID string `json:"algoClOrdId"`
		SCode       string `json:"sCode"`
		SMsg        string `json:"sMsg"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if len(out) == 0 || out[0].AlgoID == "" || out[0].SCode != "0" {
		reqJSON, _ := json.Marshal(body)
		return nil, fmt.Errorf("OKX protective stop rejected: %v (request=%s)", out, reqJSON)
	}
	return &ProtectiveStopOrder{AlgoID: out[0].AlgoID, ClientID: out[0].AlgoClOrdID, Symbol: req.Symbol, PositionSide: posSide, MarginMode: mode, Quantity: req.Quantity, TriggerPrice: req.TriggerPrice, TriggerType: req.TriggerType, CoverageMode: ProtectiveStopCoverageExactQuantity, State: "live"}, nil
}

func (t *OKXTrader) ProtectiveStopCoverageMode() string {
	return ProtectiveStopCoverageExactQuantity
}

func (t *OKXTrader) AmendProtectiveStop(algoID string, req ProtectiveStopRequest) error {
	inst, err := t.getInstrument(req.Symbol)
	if err != nil {
		return err
	}
	// amend-algos takes a single JSON object (unlike cancel-algos, which takes
	// an array); sending an array is rejected with 50002 "Incorrect json data
	// format" and the amend never succeeds.
	body := map[string]interface{}{"instId": t.convertSymbol(req.Symbol), "algoId": algoID, "newSlTriggerPx": QuantizeAndFormatPrice(req.TriggerPrice, inst.TickSz, protectiveStopRoundsDown(req.PositionSide)), "newSlOrdPx": "-1"}
	if req.CoverageMode != ProtectiveStopCoverageCloseAll {
		newSize, sizeErr := t.formatSizeExact(req.Quantity/inst.CtVal, inst)
		if sizeErr != nil {
			return sizeErr
		}
		body["newSz"] = newSize
	}
	data, err := t.doRequest("POST", okxAmendAlgoPath, body)
	if err != nil {
		return err
	}
	if ackErr := validateOKXAlgoAck(data, "amend"); ackErr != nil {
		reqJSON, _ := json.Marshal(body)
		return fmt.Errorf("%w (request=%s)", ackErr, reqJSON)
	}
	return nil
}

func (t *OKXTrader) GetProtectiveStop(algoID, symbol string) (*ProtectiveStopOrder, error) {
	paths := []string{
		fmt.Sprintf("%s?algoId=%s", okxAlgoOrderPath, url.QueryEscape(algoID)),
	}
	return t.getProtectiveStopFromPaths(paths, symbol, fmt.Sprintf("protective stop %s not found", algoID))
}

func (t *OKXTrader) GetProtectiveStopByClientID(clientID, symbol string) (*ProtectiveStopOrder, error) {
	paths := []string{
		fmt.Sprintf("%s?algoClOrdId=%s", okxAlgoOrderPath, url.QueryEscape(clientID)),
	}
	return t.getProtectiveStopFromPaths(paths, symbol, fmt.Sprintf("protective stop client id %s not found", clientID))
}

// isOKXAlgoNotExistError reports OKX error 51603 ("Order does not exist").
// OKX returns this as a top-level error code instead of an empty result set,
// so it must be treated as a confirmed absence rather than a query failure.
func isOKXAlgoNotExistError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "51603") && strings.Contains(msg, "does not exist")
}

// getProtectiveStopFromPaths queries the given endpoints in order.
// Error contract: ErrProtectiveStopNotFound is returned only when EVERY
// endpoint answered conclusively (success with no record, or OKX 51603) —
// any transient failure wins, because the order could exist on the endpoint
// that failed and the caller must not invalidate local tracking.
func (t *OKXTrader) getProtectiveStopFromPaths(paths []string, symbol string, notFound string) (*ProtectiveStopOrder, error) {
	var lastQueryErr error
	for _, path := range paths {
		data, err := t.doRequest("GET", path, nil)
		if err != nil {
			if isOKXAlgoNotExistError(err) {
				// OKX processed the lookup and confirmed there is no such
				// order on this endpoint: a conclusive answer.
				continue
			}
			lastQueryErr = err
			continue
		}
		var rows []struct {
			AlgoID          string `json:"algoId"`
			AlgoClOrdID     string `json:"algoClOrdId"`
			InstID          string `json:"instId"`
			PosSide         string `json:"posSide"`
			TdMode          string `json:"tdMode"`
			Sz              string `json:"sz"`
			CloseFraction   string `json:"closeFraction"`
			SlTriggerPx     string `json:"slTriggerPx"`
			SlTriggerPxType string `json:"slTriggerPxType"`
			State           string `json:"state"`
			OrdID           string `json:"ordId"`
			UTime           string `json:"uTime"`
		}
		if parseErr := json.Unmarshal(data, &rows); parseErr != nil {
			return nil, fmt.Errorf("decode protective stop: %w", parseErr)
		}
		if len(rows) > 0 {
			query, _ := url.Parse(path)
			if len(rows) != 1 || rows[0].InstID != t.convertSymbol(symbol) ||
				(query.Query().Get("algoId") != "" && rows[0].AlgoID != query.Query().Get("algoId")) ||
				(query.Query().Get("algoClOrdId") != "" && rows[0].AlgoClOrdID != query.Query().Get("algoClOrdId")) {
				return nil, fmt.Errorf("protective stop detail identity mismatch")
			}
			coverage, q := ProtectiveStopCoverageExactQuantity, 0.0
			if rows[0].CloseFraction == "1" {
				coverage = ProtectiveStopCoverageCloseAll
			} else {
				if rows[0].CloseFraction != "" && rows[0].CloseFraction != "0" {
					return nil, fmt.Errorf("unsupported OKX protective fraction %q", rows[0].CloseFraction)
				}
				contracts, parseErr := strconv.ParseFloat(rows[0].Sz, 64)
				if parseErr != nil {
					return nil, fmt.Errorf("parse OKX protective quantity %q: %w", rows[0].Sz, parseErr)
				}
				var quantityErr error
				q, quantityErr = t.okxContractsToBaseQuantity(symbol, contracts)
				if quantityErr != nil {
					return nil, fmt.Errorf("resolve OKX protective quantity: %w", quantityErr)
				}
			}
			px, _ := strconv.ParseFloat(rows[0].SlTriggerPx, 64)
			updated, _ := strconv.ParseInt(rows[0].UTime, 10, 64)
			order := &ProtectiveStopOrder{AlgoID: rows[0].AlgoID, ClientID: rows[0].AlgoClOrdID, Symbol: t.convertSymbolBack(rows[0].InstID), PositionSide: rows[0].PosSide, MarginMode: rows[0].TdMode, Quantity: q, TriggerPrice: px, TriggerType: rows[0].SlTriggerPxType, CoverageMode: coverage, State: rows[0].State, ActualOrderID: rows[0].OrdID}
			if updated > 0 {
				order.UpdatedAt = time.UnixMilli(updated)
			}
			return order, nil
		}
	}
	if lastQueryErr != nil {
		return nil, fmt.Errorf("protective stop query failed: %w", lastQueryErr)
	}
	return nil, fmt.Errorf("%s: %w", notFound, ErrProtectiveStopNotFound)
}

// okxContractsToBaseQuantity is the single strict unit-conversion boundary for
// OKX derivatives. Returning raw contracts when instrument metadata is
// temporarily unavailable mixes native contracts with base-asset quantities
// and can turn a healthy protective stop into a false coverage failure.
func (t *OKXTrader) okxContractsToBaseQuantity(symbol string, contracts float64) (float64, error) {
	inst, err := t.getInstrument(symbol)
	if err != nil {
		return 0, fmt.Errorf("instrument metadata unavailable for %s: %w", symbol, err)
	}
	if inst.CtVal <= 0 {
		return 0, fmt.Errorf("invalid contract value for %s", symbol)
	}
	return contracts * inst.CtVal, nil
}

func (t *OKXTrader) CancelProtectiveStop(algoID, symbol string) error {
	data, err := t.doRequest("POST", okxCancelAlgoPath, []map[string]interface{}{{"algoId": algoID, "instId": t.convertSymbol(symbol)}})
	if err != nil {
		return err
	}
	return validateOKXAlgoAck(data, "cancel")
}

func validateOKXAlgoAck(data []byte, action string) error {
	var rows []struct {
		AlgoID string `json:"algoId"`
		SCode  string `json:"sCode"`
		SMsg   string `json:"sMsg"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return fmt.Errorf("OKX %s algo acknowledgement parse failed: %w", action, err)
	}
	if len(rows) == 0 {
		return fmt.Errorf("OKX %s algo acknowledgement is empty", action)
	}
	for _, row := range rows {
		if row.SCode != "0" {
			return fmt.Errorf("OKX %s algo rejected: algoId=%s sCode=%s sMsg=%s", action, row.AlgoID, row.SCode, row.SMsg)
		}
	}
	return nil
}

// IsOKXAlgoAlreadyExists reports OKX error 51068: an algo order with the same
// algoClOrdId already exists. Copy Guard must adopt that order instead of
// treating the placement as failed.
func IsOKXAlgoAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "51068") && strings.Contains(strings.ToLower(msg), "already exists")
}

// IsOKXAlgoTerminalCancelError reports OKX error 51400: cancellation failed
// because the algo order has already been filled, canceled or purged. When the
// position is flat this is a normal terminal state, not a protection failure.
func IsOKXAlgoTerminalCancelError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "51400") &&
		(strings.Contains(msg, "filled") || strings.Contains(msg, "canceled") || strings.Contains(msg, "does not exist"))
}

// OKXTrader OKX futures trader
type OKXTrader struct {
	fillOrderModes sync.Map // Immutable order id -> confirmed tdMode, shared by continuity checks.
	apiKey         string
	secretKey      string
	passphrase     string

	// Margin mode setting
	isCrossMargin bool

	// HTTP client (proxy disabled)
	httpClient *http.Client

	// Balance cache
	cachedBalance     map[string]interface{}
	balanceCacheTime  time.Time
	balanceCacheMutex sync.RWMutex

	// Positions cache
	cachedPositions     []map[string]interface{}
	positionsCacheTime  time.Time
	positionsCacheMutex sync.RWMutex

	// Symbol margin mode cache (记录每个 symbol 的保证金模式，在 SetMarginMode 时更新)
	symbolMgnModes      map[string]string // symbol -> "cross" | "isolated"
	symbolMgnModesMutex sync.RWMutex

	// Instrument info cache
	instrumentsCache      map[string]*OKXInstrument
	instrumentsCacheTime  time.Time
	instrumentsCacheMutex sync.RWMutex
	instrumentsLoadMutex  sync.Mutex

	// Cache duration
	cacheDuration time.Duration
}

// OKXInstrument OKX instrument info
type OKXInstrument struct {
	InstID     string  // Instrument ID
	InstType   string  // Instrument type (SWAP)
	CtVal      float64 // Contract value
	CtMult     float64 // Contract multiplier
	LotSz      float64 // Minimum order size
	MinSz      float64 // Minimum order size
	MaxMktSz   float64 // Maximum market order size
	TickSz     float64 // Minimum price increment
	CtType     string  // Contract type
	State      string
	BaseCcy    string
	QuoteCcy   string
	SettleCcy  string
	CtValCcy   string
	Uly        string
	InstFamily string
	MaxLever   int // Maximum leverage the venue allows for this instrument
}

// OKXResponse OKX API response
type OKXResponse struct {
	Code string          `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// genOkxClOrdID generates OKX order ID
func genOkxClOrdID() string {
	timestamp := time.Now().UnixNano() % 10000000000000
	randomBytes := make([]byte, 4)
	rand.Read(randomBytes)
	randomHex := hex.EncodeToString(randomBytes)
	// OKX clOrdId max 32 characters
	orderID := fmt.Sprintf("%s%d%s", okxTag, timestamp, randomHex)
	if len(orderID) > 32 {
		orderID = orderID[:32]
	}
	return orderID
}

// NewOKXTrader creates OKX trader
func NewOKXTrader(apiKey, secretKey, passphrase string) *OKXTrader {
	trader := NewOKXQueryTrader(apiKey, secretKey, passphrase)
	// Preserve normal trading initialization; queries must not change venue settings.
	if err := trader.setPositionMode(); err != nil {
		logger.Infof("⚠️ Failed to set OKX position mode: %v (ignore if already in dual mode)", err)
	}
	return trader
}

// NewOKXQueryTrader constructs an adapter without making any venue mutations.
func NewOKXQueryTrader(apiKey, secretKey, passphrase string) *OKXTrader {
	// Use default transport which respects system proxy settings
	// OKX requires proxy in China due to DNS pollution
	httpClient := &http.Client{
		Timeout:   30 * time.Second,
		Transport: http.DefaultTransport,
	}

	trader := &OKXTrader{
		apiKey:           apiKey,
		secretKey:        secretKey,
		passphrase:       passphrase,
		httpClient:       httpClient,
		cacheDuration:    15 * time.Second,
		instrumentsCache: make(map[string]*OKXInstrument),
		symbolMgnModes:   make(map[string]string), // 按 symbol 缓存保证金模式
	}

	return trader
}

// setPositionMode sets dual position mode
func (t *OKXTrader) setPositionMode() error {
	body := map[string]string{
		"posMode": "long_short_mode", // Dual position mode
	}

	_, err := t.doRequest("POST", okxPositionModePath, body)
	if err != nil {
		// Ignore error if already in dual position mode
		if strings.Contains(err.Error(), "already") || strings.Contains(err.Error(), "Position mode is not modified") {
			logger.Infof("  ✓ OKX account is already in dual position mode")
			return nil
		}
		return err
	}

	logger.Infof("  ✓ OKX account switched to dual position mode")
	return nil
}

// ValidateCopyGuardPositionMode verifies that OKX actually operates in
// long_short_mode. A best-effort constructor call is insufficient because OKX
// can reject a mode switch while positions or orders exist.
func (t *OKXTrader) ValidateCopyGuardPositionMode() error {
	readMode := func() (string, error) {
		data, err := t.doRequest("GET", okxAccountConfigPath, nil)
		if err != nil {
			return "", err
		}
		var configs []struct {
			PositionMode string `json:"posMode"`
		}
		if err = json.Unmarshal(data, &configs); err != nil {
			return "", fmt.Errorf("parse OKX account configuration: %w", err)
		}
		if len(configs) == 0 {
			return "", fmt.Errorf("OKX account configuration is empty")
		}
		return configs[0].PositionMode, nil
	}
	mode, err := readMode()
	if err != nil {
		return fmt.Errorf("query OKX position mode: %w", err)
	}
	if mode == "long_short_mode" {
		return nil
	}
	if err = t.setPositionMode(); err != nil {
		return fmt.Errorf("set OKX long/short mode: %w", err)
	}
	mode, err = readMode()
	if err != nil {
		return fmt.Errorf("verify OKX long/short mode: %w", err)
	}
	if mode != "long_short_mode" {
		return fmt.Errorf("OKX account position mode is %q after mode change, want long_short_mode", mode)
	}
	return nil
}

// sign generates OKX API signature
func (t *OKXTrader) sign(timestamp, method, requestPath, body string) string {
	preHash := timestamp + method + requestPath + body
	h := hmac.New(sha256.New, []byte(t.secretKey))
	h.Write([]byte(preHash))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// doRequest executes HTTP request
func (t *OKXTrader) doRequest(method, path string, body interface{}) ([]byte, error) {
	var bodyBytes []byte
	var err error

	if body != nil {
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("failed to serialize request body: %w", err)
		}
	}

	timestamp := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	signature := t.sign(timestamp, method, path, string(bodyBytes))

	req, err := http.NewRequest(method, okxBaseURL+path, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("OK-ACCESS-KEY", t.apiKey)
	req.Header.Set("OK-ACCESS-SIGN", signature)
	req.Header.Set("OK-ACCESS-TIMESTAMP", timestamp)
	req.Header.Set("OK-ACCESS-PASSPHRASE", t.passphrase)
	req.Header.Set("Content-Type", "application/json")
	// Set request header
	req.Header.Set("x-simulated-trading", "0")

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	var okxResp OKXResponse
	if err := json.Unmarshal(respBody, &okxResp); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	// code=1 indicates partial success, need to check specific results in data
	// code=2 indicates complete failure
	if okxResp.Code != "0" && okxResp.Code != "1" {
		return nil, fmt.Errorf("OKX API error: code=%s, msg=%s", okxResp.Code, okxResp.Msg)
	}

	return okxResp.Data, nil
}

// convertSymbol converts generic symbol to OKX format
// e.g. BTCUSDT -> BTC-USDT-SWAP
func (t *OKXTrader) convertSymbol(symbol string) string {
	instID, _, _, err := parseOKXExecutionSymbol(symbol)
	if err != nil {
		return strings.ToUpper(strings.TrimSpace(symbol))
	}
	return instID
}

func parseOKXExecutionSymbol(symbol string) (instID, base, quote string, err error) {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	parts := strings.Split(symbol, "-")
	if len(parts) == 3 && parts[2] == "SWAP" && parts[0] != "" && parts[1] != "" {
		return symbol, parts[0], parts[1], nil
	}
	for _, candidate := range []string{"USDT", "USDC", "USD1"} {
		if strings.HasSuffix(symbol, candidate) && len(symbol) > len(candidate) {
			base = strings.TrimSuffix(symbol, candidate)
			return fmt.Sprintf("%s-%s-SWAP", base, candidate), base, candidate, nil
		}
	}
	return "", "", "", fmt.Errorf("%w: cannot determine exact quote asset for %s", ErrExecutionInstrumentUnsupported, symbol)
}

func (t *OKXTrader) ResolveExecutionInstrument(symbol string) (*ExecutionInstrument, error) {
	instID, base, quote, err := parseOKXExecutionSymbol(symbol)
	if err != nil {
		return nil, err
	}
	inst, err := t.getInstrument(symbol)
	if err != nil {
		return nil, fmt.Errorf("%w: OKX %s: %v", ErrExecutionInstrumentUnsupported, instID, err)
	}
	if !okxSwapCatalogIdentityMatches(inst, instID, base, quote) {
		return nil, fmt.Errorf("%w: OKX catalog identity mismatch for %s (type=%s state=%s base=%s quote=%s settle=%s ctValCcy=%s uly=%s family=%s)",
			ErrExecutionInstrumentUnsupported, instID, inst.InstType, inst.State, inst.BaseCcy, inst.QuoteCcy,
			inst.SettleCcy, inst.CtValCcy, inst.Uly, inst.InstFamily)
	}
	if inst.CtVal <= 0 || inst.LotSz <= 0 || inst.MinSz <= 0 || inst.TickSz <= 0 {
		return nil, fmt.Errorf("%w: incomplete OKX precision metadata for %s", ErrExecutionInstrumentUnsupported, instID)
	}
	if !strings.EqualFold(inst.CtType, "linear") {
		return nil, fmt.Errorf("%w: unsupported OKX contract type %q for %s", ErrExecutionInstrumentUnsupported, inst.CtType, instID)
	}
	return &ExecutionInstrument{SourceSymbol: base + quote, NativeSymbol: instID, BaseAsset: base, QuoteAsset: quote, SettleAsset: quote, MarketType: "SWAP", ContractType: inst.CtType, Status: inst.State, PriceTickSize: inst.TickSz, BaseQuantityStep: inst.LotSz * inst.CtVal, NativeQuantityStep: inst.LotSz, MinBaseQuantity: inst.MinSz * inst.CtVal}, nil
}

// OKX leaves baseCcy/quoteCcy empty for derivatives. The exact derivative
// identity is carried by instId plus settleCcy, with ctValCcy/uly/instFamily
// providing optional corroboration. Treat populated optional fields as hard
// constraints, but never require SPOT-only fields for a SWAP.
func okxSwapCatalogIdentityMatches(inst *OKXInstrument, instID, base, quote string) bool {
	if inst == nil || !strings.EqualFold(inst.InstID, instID) ||
		!strings.EqualFold(inst.InstType, "SWAP") || !strings.EqualFold(inst.State, "live") ||
		!strings.EqualFold(inst.SettleCcy, quote) {
		return false
	}
	if inst.BaseCcy != "" && !strings.EqualFold(inst.BaseCcy, base) {
		return false
	}
	if inst.QuoteCcy != "" && !strings.EqualFold(inst.QuoteCcy, quote) {
		return false
	}
	if inst.CtValCcy != "" && !strings.EqualFold(inst.CtValCcy, base) {
		return false
	}
	wantFamily := base + "-" + quote
	if inst.Uly != "" && !strings.EqualFold(inst.Uly, wantFamily) {
		return false
	}
	if inst.InstFamily != "" && !strings.EqualFold(inst.InstFamily, wantFamily) {
		return false
	}
	return true
}

// convertSymbolBack converts OKX format back to generic symbol
// e.g. BTC-USDT-SWAP -> BTCUSDT
func (t *OKXTrader) convertSymbolBack(instId string) string {
	parts := strings.Split(instId, "-")
	if len(parts) >= 2 {
		return parts[0] + parts[1]
	}
	return instId
}

// GetBalance gets account balance
func (t *OKXTrader) GetBalance() (map[string]interface{}, error) {
	// Check cache
	t.balanceCacheMutex.RLock()
	if t.cachedBalance != nil && time.Since(t.balanceCacheTime) < t.cacheDuration {
		t.balanceCacheMutex.RUnlock()
		logger.Debugf("✓ Using cached OKX account balance")
		return t.cachedBalance, nil
	}
	t.balanceCacheMutex.RUnlock()

	logger.Debugf("🔄 Calling OKX API to get account balance...")
	data, err := t.doRequest("GET", okxAccountPath, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get account balance: %w", err)
	}

	var balances []struct {
		TotalEq string `json:"totalEq"`
		AdjEq   string `json:"adjEq"`
		IsoEq   string `json:"isoEq"`
		OrdFroz string `json:"ordFroz"`
		Details []struct {
			Ccy      string `json:"ccy"`
			Eq       string `json:"eq"`
			CashBal  string `json:"cashBal"`
			AvailBal string `json:"availBal"`
			UPL      string `json:"upl"`
		} `json:"details"`
	}

	if err := json.Unmarshal(data, &balances); err != nil {
		return nil, fmt.Errorf("failed to parse balance data: %w", err)
	}

	if len(balances) == 0 {
		return nil, fmt.Errorf("no balance data received")
	}

	balance := balances[0]

	// Find USDT balance
	var usdtAvail, usdtUPL float64
	for _, detail := range balance.Details {
		if detail.Ccy == "USDT" {
			usdtAvail, _ = strconv.ParseFloat(detail.AvailBal, 64)
			usdtUPL, _ = strconv.ParseFloat(detail.UPL, 64)
			break
		}
	}

	totalEq, _ := strconv.ParseFloat(balance.TotalEq, 64)

	// OKX totalEq 已包含未实现盈亏（eq = cashBal + upl），而下游
	// auto_trader 统一按 totalEquity = totalWalletBalance + totalUnrealizedProfit 汇总。
	// 因此这里必须扣除同一口径的 UPL，否则持仓时 UPL 会被计入两次。
	// 扣减量与 totalUnrealizedProfit 取值严格一致，保证
	// totalWalletBalance + totalUnrealizedProfit == totalEq。
	walletBalance := totalEq - usdtUPL

	result := map[string]interface{}{
		"totalWalletBalance":    walletBalance, // 钱包余额（不含未实现盈亏），与其他交易所适配器口径一致
		"availableBalance":      usdtAvail,
		"totalUnrealizedProfit": usdtUPL,
		"total_equity":          totalEq, // 权威账户权益，供只取权益的调用方精确使用
	}

	logger.Infof("✓ OKX balance: Total equity=%.2f, Wallet=%.2f, Available=%.2f, Unrealized PnL=%.2f", totalEq, walletBalance, usdtAvail, usdtUPL)

	// Update cache
	t.balanceCacheMutex.Lock()
	t.cachedBalance = result
	t.balanceCacheTime = time.Now()
	t.balanceCacheMutex.Unlock()

	return result, nil
}

// GetPositions gets all positions
func (t *OKXTrader) GetPositions() ([]map[string]interface{}, error) {
	// Check cache
	// 有效性基于时间而非 cachedPositions != nil：空仓账户的合法结果是空切片，
	// 若用 nil 判断，空仓时缓存永远不生效 → 每次查询都打真实 API（50011 根因之一）
	t.positionsCacheMutex.RLock()
	if !t.positionsCacheTime.IsZero() && time.Since(t.positionsCacheTime) < t.cacheDuration {
		// 确保缓存数据中的 mgnMode 不为空（可能在缓存时 OKX API 返回了空值）
		result := t.ensureMgnModeInPositions(t.cachedPositions)
		t.positionsCacheMutex.RUnlock()
		logger.Debugf("✓ Using cached OKX positions")
		return result, nil
	}
	t.positionsCacheMutex.RUnlock()

	logger.Debugf("🔄 Calling OKX API to get positions...")
	data, err := t.doRequest("GET", okxPositionPath+"?instType=SWAP", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get positions: %w", err)
	}

	var positions []struct {
		InstId  string `json:"instId"`
		PosSide string `json:"posSide"`
		Pos     string `json:"pos"`
		AvgPx   string `json:"avgPx"`
		MarkPx  string `json:"markPx"`
		Upl     string `json:"upl"`
		Lever   string `json:"lever"`
		LiqPx   string `json:"liqPx"`
		Margin  string `json:"margin"`
		MgnMode string `json:"mgnMode"` // "cross" | "isolated" 保证金模式
		CTime   string `json:"cTime"`   // Position created time (ms)
		UTime   string `json:"uTime"`   // Position last update time (ms)
		PosId   string `json:"posId"`   // 仓位唯一标识
	}

	if err := json.Unmarshal(data, &positions); err != nil {
		return nil, fmt.Errorf("failed to parse position data: %w", err)
	}

	// 空仓时保持空切片（非 nil），使"无持仓"成为可缓存状态
	result := make([]map[string]interface{}, 0, len(positions))
	for _, pos := range positions {
		contractCount, _ := strconv.ParseFloat(pos.Pos, 64)
		if contractCount == 0 {
			continue
		}

		entryPrice, _ := strconv.ParseFloat(pos.AvgPx, 64)
		markPrice, _ := strconv.ParseFloat(pos.MarkPx, 64)
		upl, _ := strconv.ParseFloat(pos.Upl, 64)
		leverage, _ := strconv.ParseFloat(pos.Lever, 64)
		liqPrice, _ := strconv.ParseFloat(pos.LiqPx, 64)

		// Convert symbol format
		symbol := t.convertSymbolBack(pos.InstId)

		// Determine direction and ensure contractCount is positive
		side := "long"
		if pos.PosSide == "short" {
			side = "short"
		}
		// OKX short position's pos is negative, need to take absolute value
		if contractCount < 0 {
			contractCount = -contractCount
		}

		// Convert contract count to actual position amount (in base asset)
		// positionAmt = contractCount * ctVal
		posAmt, quantityErr := t.okxContractsToBaseQuantity(symbol, contractCount)
		if quantityErr != nil {
			return nil, fmt.Errorf("resolve OKX position quantity: %w", quantityErr)
		}
		logger.Debugf("  📊 OKX position %s: contracts=%.4f, posAmt=%.6f", symbol, contractCount, posAmt)

		// Parse timestamps
		cTime, _ := strconv.ParseInt(pos.CTime, 10, 64)
		uTime, _ := strconv.ParseInt(pos.UTime, 10, 64)

		// 保证金模式：优先使用 API 返回值，其次使用缓存，最后默认 cross
		mgnMode := pos.MgnMode
		if mgnMode == "" {
			// 尝试从缓存获取（优先级：symbol_side_pending > symbol > 默认 cross）
			t.symbolMgnModesMutex.RLock()
			pendingKey := symbol + "_" + side + "_pending"
			if cached, ok := t.symbolMgnModes[pendingKey]; ok {
				mgnMode = cached
				logger.Debugf("  📝 OKX position %s %s mgnMode 使用 pending 缓存: %s", symbol, side, mgnMode)
			} else if cached, ok := t.symbolMgnModes[symbol]; ok {
				mgnMode = cached
				logger.Debugf("  📝 OKX position %s %s mgnMode 使用 symbol 缓存: %s", symbol, side, mgnMode)
			} else {
				mgnMode = "cross" // 默认全仓
				logger.Debugf("  ⚠️ OKX position %s %s mgnMode 为空，使用默认值: cross", symbol, side)
			}
			t.symbolMgnModesMutex.RUnlock()
		}

		// 记录已确认的仓位 mgnMode（用 symbol_side_mgnMode 作为精确 key）
		// 这样后续查询时可以精确获取每个仓位的 mgnMode
		positionKey := symbol + "_" + side + "_" + mgnMode
		t.symbolMgnModesMutex.Lock()
		t.symbolMgnModes[positionKey] = mgnMode
		t.symbolMgnModesMutex.Unlock()

		posMap := map[string]interface{}{
			"symbol":           symbol,
			"positionAmt":      posAmt,
			"entryPrice":       entryPrice,
			"markPrice":        markPrice,
			"unRealizedProfit": upl,
			"leverage":         leverage,
			"liquidationPrice": liqPrice,
			"side":             side,
			"mgnMode":          mgnMode,   // 保证金模式：cross/isolated
			"createdTime":      cTime,     // Position open time (ms)
			"updatedTime":      uTime,     // Position last update time (ms)
			"posId":            pos.PosId, // 仓位唯一标识（OKX 独有）
		}
		logger.Debugf("  📊 OKX position: %s %s mgnMode=%s posId=%s size=%.4f", symbol, side, mgnMode, pos.PosId, posAmt)
		result = append(result, posMap)
	}

	// Update cache
	t.positionsCacheMutex.Lock()
	t.cachedPositions = result
	t.positionsCacheTime = time.Now()
	t.positionsCacheMutex.Unlock()

	return result, nil
}

func (t *OKXTrader) invalidatePositionsCache() {
	t.positionsCacheMutex.Lock()
	t.cachedPositions = nil
	t.positionsCacheTime = time.Time{}
	t.positionsCacheMutex.Unlock()
}

// GetPositionsFresh is used by Copy Guard after an order mutation.
func (t *OKXTrader) GetPositionsFresh() ([]map[string]interface{}, error) {
	t.invalidatePositionsCache()
	return t.GetPositions()
}

// ensureMgnModeInPositions 确保持仓数据中的 mgnMode 不为空
// 用于处理从缓存返回数据时，可能存在的空 mgnMode 情况
func (t *OKXTrader) ensureMgnModeInPositions(positions []map[string]interface{}) []map[string]interface{} {
	result := make([]map[string]interface{}, len(positions))
	for i, pos := range positions {
		// 复制 map（避免修改原缓存数据）
		newPos := make(map[string]interface{})
		for k, v := range pos {
			newPos[k] = v
		}

		// 检查并修复空的 mgnMode
		mgnMode, _ := newPos["mgnMode"].(string)
		if mgnMode == "" {
			symbol, _ := newPos["symbol"].(string)
			side, _ := newPos["side"].(string)

			// 尝试从缓存获取（优先级：已确认的 > pending > symbol > 默认 cross）
			t.symbolMgnModesMutex.RLock()

			// 1. 尝试已确认的仓位 mgnMode（symbol_side_cross 或 symbol_side_isolated）
			crossKey := symbol + "_" + side + "_cross"
			isolatedKey := symbol + "_" + side + "_isolated"
			pendingKey := symbol + "_" + side + "_pending"

			if _, ok := t.symbolMgnModes[isolatedKey]; ok {
				mgnMode = "isolated"
				logger.Debugf("  📝 修复缓存 %s %s mgnMode 使用已确认 key: isolated", symbol, side)
			} else if _, ok := t.symbolMgnModes[crossKey]; ok {
				mgnMode = "cross"
				logger.Debugf("  📝 修复缓存 %s %s mgnMode 使用已确认 key: cross", symbol, side)
			} else if cached, ok := t.symbolMgnModes[pendingKey]; ok {
				// 2. 尝试 pending 缓存
				mgnMode = cached
				logger.Debugf("  📝 修复缓存 %s %s mgnMode 使用 pending: %s", symbol, side, mgnMode)
			} else if cached, ok := t.symbolMgnModes[symbol]; ok {
				// 3. 尝试 symbol 缓存
				mgnMode = cached
				logger.Debugf("  📝 修复缓存 %s %s mgnMode 使用 symbol: %s", symbol, side, mgnMode)
			} else {
				// 4. 默认 cross
				mgnMode = "cross"
				logger.Debugf("  ⚠️ 修复缓存 %s %s mgnMode 使用默认: cross", symbol, side)
			}
			t.symbolMgnModesMutex.RUnlock()

			newPos["mgnMode"] = mgnMode
		}

		result[i] = newPos
	}
	return result
}

// getInstrument gets instrument info
func (t *OKXTrader) getInstrument(symbol string) (*OKXInstrument, error) {
	instId := t.convertSymbol(symbol)

	// Check cache
	t.instrumentsCacheMutex.RLock()
	if inst, ok := t.instrumentsCache[instId]; ok && time.Since(t.instrumentsCacheTime) < 5*time.Minute {
		t.instrumentsCacheMutex.RUnlock()
		return inst, nil
	}
	t.instrumentsCacheMutex.RUnlock()
	t.instrumentsLoadMutex.Lock()
	defer t.instrumentsLoadMutex.Unlock()
	// Another goroutine may have populated the shared catalog while this one
	// waited. Recheck before issuing a public API request.
	t.instrumentsCacheMutex.RLock()
	if inst, ok := t.instrumentsCache[instId]; ok && time.Since(t.instrumentsCacheTime) < 5*time.Minute {
		t.instrumentsCacheMutex.RUnlock()
		return inst, nil
	}
	t.instrumentsCacheMutex.RUnlock()

	// Load the complete SWAP catalog once. Cold start previously issued one
	// request per held symbol and regularly hit OKX 50011 before protection was
	// rebuilt.
	path := fmt.Sprintf("%s?instType=SWAP", okxInstrumentsPath)
	data, err := t.doRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}

	var instruments []struct {
		InstId     string `json:"instId"`
		InstType   string `json:"instType"`
		CtVal      string `json:"ctVal"`
		CtMult     string `json:"ctMult"`
		LotSz      string `json:"lotSz"`
		MinSz      string `json:"minSz"`
		MaxMktSz   string `json:"maxMktSz"` // Maximum market order size
		TickSz     string `json:"tickSz"`
		CtType     string `json:"ctType"`
		State      string `json:"state"`
		BaseCcy    string `json:"baseCcy"`
		QuoteCcy   string `json:"quoteCcy"`
		SettleCcy  string `json:"settleCcy"`
		CtValCcy   string `json:"ctValCcy"`
		Uly        string `json:"uly"`
		InstFamily string `json:"instFamily"`
		Lever      string `json:"lever"` // Maximum leverage
	}

	if err := json.Unmarshal(data, &instruments); err != nil {
		return nil, err
	}

	if len(instruments) == 0 {
		return nil, fmt.Errorf("instrument info not found: %s", instId)
	}

	loaded := make(map[string]*OKXInstrument, len(instruments))
	for _, inst := range instruments {
		ctVal, _ := strconv.ParseFloat(inst.CtVal, 64)
		ctMult, _ := strconv.ParseFloat(inst.CtMult, 64)
		lotSz, _ := strconv.ParseFloat(inst.LotSz, 64)
		minSz, _ := strconv.ParseFloat(inst.MinSz, 64)
		maxMktSz, _ := strconv.ParseFloat(inst.MaxMktSz, 64)
		tickSz, _ := strconv.ParseFloat(inst.TickSz, 64)
		maxLever, _ := strconv.ParseFloat(inst.Lever, 64)
		loaded[inst.InstId] = &OKXInstrument{InstID: inst.InstId, InstType: inst.InstType, CtVal: ctVal, CtMult: ctMult, LotSz: lotSz, MinSz: minSz, MaxMktSz: maxMktSz, TickSz: tickSz, CtType: inst.CtType, State: inst.State, BaseCcy: inst.BaseCcy, QuoteCcy: inst.QuoteCcy, SettleCcy: inst.SettleCcy, CtValCcy: inst.CtValCcy, Uly: inst.Uly, InstFamily: inst.InstFamily, MaxLever: int(maxLever)}
	}
	t.instrumentsCacheMutex.Lock()
	for key, inst := range loaded {
		t.instrumentsCache[key] = inst
	}
	t.instrumentsCacheTime = time.Now()
	t.instrumentsCacheMutex.Unlock()
	instrument := loaded[instId]
	if instrument == nil {
		return nil, fmt.Errorf("instrument info not found: %s", instId)
	}
	return instrument, nil
}

// SetMarginMode sets margin mode for a symbol.
//
// 重要说明（PR-5 / 修复 H）：OKX 的"逐仓 / 全仓"在开仓 API 中通过 `tdMode` 参数
// 直接指定，不依赖账户级或合约级的全局设置。OKX 统一账户（Unified Account，
// 当前线上跟单账户的主流形态）下也没有暴露逐合约切换保证金模式的官方 API；
// 原本调用的 `/api/v5/account/set-isolated-mode` 端点在统一账户下会返回
// `code=51000, msg=Parameter type error`，旧实现虽吞掉了错误，但每 3s 跟单
// 轮询都会触发，产生大量噪声日志、误导排查。
//
// 实际行为：
//   - 维护本地缓存（isCrossMargin、symbolMgnModes、pending 标记、cachedPositions 清空）
//   - 不再发起任何 HTTP 请求，由开仓 API 的 tdMode 在订单上精确生效
//
// 副作用对比（修复前 vs 修复后）：
//   - 缓存语义：完全一致
//   - 跟单准确性：完全一致（依然由 tdMode 在订单上生效）
//   - 日志噪声：消失（OKX 51000 错误不再每 3s 出现）
//   - 网络成本：每次开仓少一次失败 HTTP 调用
func (t *OKXTrader) SetMarginMode(symbol string, isCrossMargin bool) error {
	mgnMode := "isolated"
	if isCrossMargin {
		mgnMode = "cross"
	}

	t.isCrossMargin = isCrossMargin

	t.symbolMgnModesMutex.Lock()
	t.symbolMgnModes[symbol] = mgnMode
	t.symbolMgnModes[symbol+"_long_pending"] = mgnMode
	t.symbolMgnModes[symbol+"_short_pending"] = mgnMode
	t.symbolMgnModesMutex.Unlock()

	// 缓存有效性判断基于 positionsCacheTime，必须走统一失效入口（同时清时间戳）
	t.invalidatePositionsCache()

	logger.Debugf("  📝 [OKX] 缓存 %s 待开仓保证金模式: %s（不调用 set-isolated-mode，依赖订单 tdMode）",
		symbol, mgnMode)
	return nil
}

// getMgnMode 获取当前保证金模式字符串
func (t *OKXTrader) getMgnMode() string {
	if t.isCrossMargin {
		return "cross"
	}
	return "isolated"
}

// SetLeverage sets leverage for both directions (used for general cases)
func (t *OKXTrader) SetLeverage(symbol string, leverage int) error {
	instId := t.convertSymbol(symbol)

	// Set leverage for both long and short
	for _, posSide := range []string{"long", "short"} {
		body := map[string]interface{}{
			"instId":  instId,
			"lever":   strconv.Itoa(leverage),
			"mgnMode": t.getMgnMode(), // 使用当前设置的保证金模式
			"posSide": posSide,
		}

		_, err := t.doRequest("POST", okxLeveragePath, body)
		if err != nil {
			// Ignore if already at target leverage
			if strings.Contains(err.Error(), "same") {
				continue
			}
			logger.Infof("  ⚠️ Failed to set %s %s leverage: %v", symbol, posSide, err)
		}
	}

	logger.Infof("  ✓ %s leverage set to %dx", symbol, leverage)
	return nil
}

// capLeverageToInstrument lowers a requested leverage to the instrument's
// maximum, so a synced leader leverage or a configured fixed leverage above
// the venue limit still opens instead of being rejected. Unknown limits keep
// the request unchanged.
func (t *OKXTrader) capLeverageToInstrument(symbol string, leverage int) int {
	inst, err := t.getInstrument(symbol)
	if err != nil || inst == nil || inst.MaxLever <= 0 || leverage <= inst.MaxLever {
		return leverage
	}
	logger.Infof("  📊 %s leverage %dx exceeds OKX maximum %dx, using %dx", symbol, leverage, inst.MaxLever, inst.MaxLever)
	return inst.MaxLever
}

// setLeverageForSide sets leverage for a specific direction only
// This prevents overwriting leverage of existing positions in the opposite direction
func (t *OKXTrader) setLeverageForSide(symbol string, leverage int, posSide string) error {
	instId := t.convertSymbol(symbol)

	body := map[string]interface{}{
		"instId":  instId,
		"lever":   strconv.Itoa(leverage),
		"mgnMode": t.getMgnMode(), // 使用当前设置的保证金模式
		"posSide": posSide,
	}

	_, err := t.doRequest("POST", okxLeveragePath, body)
	if err != nil {
		// Ignore if already at target leverage
		if strings.Contains(err.Error(), "same") {
			logger.Infof("  ✓ %s %s leverage already at %dx", symbol, posSide, leverage)
			return nil
		}
		return fmt.Errorf("failed to set %s %s leverage: %w", symbol, posSide, err)
	}

	logger.Infof("  ✓ %s %s leverage set to %dx", symbol, posSide, leverage)
	return nil
}

// OpenLong opens long position
func (t *OKXTrader) OpenLong(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	return t.openLong(symbol, quantity, leverage, true, "", nil)
}

func (t *OKXTrader) OpenLongPreservingOrders(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	return t.openLong(symbol, quantity, leverage, false, "", nil)
}

func (t *OKXTrader) OpenLongPreservingOrdersWithClientID(symbol string, quantity float64, leverage int, clientOrderID string) (map[string]interface{}, error) {
	return t.openLong(symbol, quantity, leverage, false, clientOrderID, nil)
}

func (t *OKXTrader) ExecuteCopyTradeMarketOrder(request CopyTradeMarketOrderRequest) (map[string]interface{}, error) {
	switch request.Action {
	case "open_long":
		return t.openLong(request.Symbol, request.Quantity, request.Leverage, false, request.ClientOrderID, request.BeforeSubmit, request.OnLeverageConfirmed)
	case "open_short":
		return t.openShort(request.Symbol, request.Quantity, request.Leverage, false, request.ClientOrderID, request.BeforeSubmit, request.OnLeverageConfirmed)
	case "close_long", "reduce_long":
		return t.closeLong(request.Symbol, request.Quantity, false, request.ClientOrderID, request.BeforeSubmit)
	case "close_short", "reduce_short":
		return t.closeShort(request.Symbol, request.Quantity, false, request.ClientOrderID, request.BeforeSubmit)
	default:
		return nil, fmt.Errorf("unsupported OKX copy market action %q", request.Action)
	}
}

func (t *OKXTrader) openLong(symbol string, quantity float64, leverage int, cancelExisting bool, clientOrderID string, beforeSubmit func() error, leverageObservers ...func(int)) (map[string]interface{}, error) {
	idempotent := clientOrderID != ""
	if clientOrderID == "" {
		clientOrderID = genOkxClOrdID()
	}
	if idempotent {
		if existing, found, err := t.lookupIdempotentOKXOrder(symbol, clientOrderID); err != nil || found {
			if found && err == nil && beforeSubmit != nil {
				if err = beforeSubmit(); err != nil {
					return nil, err
				}
			}
			return existing, err
		}
	}
	// Cancel old orders
	if cancelExisting {
		t.CancelAllOrders(symbol)
	}

	// Set leverage for long direction only (don't affect existing short positions)
	// 良性"已是目标杠杆"已在 setLeverageForSide 内放行，走到 err != nil 是真失败。
	// M12：跟单路径（idempotent，带 clOrdId）fail-closed，对齐 Binance copy
	// 路径——杠杆未同步就下单会让风险敞口偏离领航员、保证金计算失真；
	// AI 路径保持 WARN 不阻断（杠杆偏差由决策层自行兜底）。
	leverage = t.capLeverageToInstrument(symbol, leverage)
	if err := t.setLeverageForSide(symbol, leverage, "long"); err != nil {
		if idempotent {
			return nil, fmt.Errorf("refusing to open copy-trade long with unsynced leverage: %w", err)
		}
		logger.Warnf("  ⚠️ Failed to set leverage %dx for %s long (继续下单，实际杠杆可能为旧值): %v", leverage, symbol, err)
	} else {
		notifyLeverageConfirmed(leverage, leverageObservers)
	}

	instId := t.convertSymbol(symbol)

	// Get instrument info and calculate contract size
	inst, err := t.getInstrument(symbol)
	if err != nil {
		return nil, fmt.Errorf("failed to get instrument info: %w", err)
	}

	// OKX uses contract count, need to convert quantity (in base asset) to contract count
	// sz = quantity / ctVal (number of contracts = asset amount / asset per contract)
	sz := quantity / inst.CtVal
	szStr := t.formatSize(sz, inst)
	if idempotent {
		szStr, err = t.formatSizeExact(sz, inst)
		if err != nil {
			return nil, err
		}
	}

	logger.Infof("  📊 OKX OpenLong: quantity=%.6f, ctVal=%.6f, contracts=%.2f", quantity, inst.CtVal, sz)

	// Check max market order size limit
	if inst.MaxMktSz > 0 && sz > inst.MaxMktSz {
		logger.Infof("  ⚠️ OKX market order size %.2f exceeds max %.2f, reducing to max", sz, inst.MaxMktSz)
		sz = inst.MaxMktSz
		szStr = t.formatSize(sz, inst)
		if idempotent {
			szStr, err = t.formatSizeExact(sz, inst)
			if err != nil {
				return nil, err
			}
		}
	}

	body := map[string]interface{}{
		"instId":  instId,
		"tdMode":  t.getMgnMode(), // 使用当前设置的保证金模式
		"side":    "buy",
		"posSide": "long",
		"ordType": "market",
		"sz":      szStr,
		"clOrdId": clientOrderID,
		"tag":     okxTag,
	}

	if beforeSubmit != nil {
		if err = beforeSubmit(); err != nil {
			return nil, err
		}
	}
	data, err := t.doRequest("POST", okxOrderPath, body)
	if err != nil {
		if idempotent {
			if existing, found, lookupErr := t.lookupIdempotentOKXOrder(symbol, clientOrderID); found {
				return existing, lookupErr
			} else if lookupErr != nil {
				return nil, fmt.Errorf("failed to open long position: %v; post-error lookup: %w", err, lookupErr)
			}
		}
		return nil, fmt.Errorf("failed to open long position: %w", err)
	}

	var orders []struct {
		OrdId   string `json:"ordId"`
		ClOrdId string `json:"clOrdId"`
		SCode   string `json:"sCode"`
		SMsg    string `json:"sMsg"`
	}

	if err := json.Unmarshal(data, &orders); err != nil {
		return nil, fmt.Errorf("failed to parse order response: %w", err)
	}

	if len(orders) == 0 || orders[0].SCode != "0" {
		msg := "unknown error"
		if len(orders) > 0 {
			msg = orders[0].SMsg
		}
		if idempotent {
			if existing, found, lookupErr := t.lookupIdempotentOKXOrder(symbol, clientOrderID); found {
				return existing, lookupErr
			} else if lookupErr != nil {
				return nil, fmt.Errorf("failed to open long position: %s; response lookup: %w", msg, lookupErr)
			}
		}
		return nil, fmt.Errorf("failed to open long position: %s", msg)
	}

	logger.Infof("✓ OKX opened long position successfully: %s size: %s", symbol, szStr)
	logger.Infof("  Order ID: %s", orders[0].OrdId)
	t.invalidatePositionsCache()

	return map[string]interface{}{
		"orderId": orders[0].OrdId,
		"clOrdId": orders[0].ClOrdId,
		"symbol":  symbol,
		"status":  "FILLED",
	}, nil
}

// OpenShort opens short position
func (t *OKXTrader) OpenShort(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	return t.openShort(symbol, quantity, leverage, true, "", nil)
}

func (t *OKXTrader) OpenShortPreservingOrders(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	return t.openShort(symbol, quantity, leverage, false, "", nil)
}

func (t *OKXTrader) OpenShortPreservingOrdersWithClientID(symbol string, quantity float64, leverage int, clientOrderID string) (map[string]interface{}, error) {
	return t.openShort(symbol, quantity, leverage, false, clientOrderID, nil)
}

func (t *OKXTrader) openShort(symbol string, quantity float64, leverage int, cancelExisting bool, clientOrderID string, beforeSubmit func() error, leverageObservers ...func(int)) (map[string]interface{}, error) {
	idempotent := clientOrderID != ""
	if clientOrderID == "" {
		clientOrderID = genOkxClOrdID()
	}
	if idempotent {
		if existing, found, err := t.lookupIdempotentOKXOrder(symbol, clientOrderID); err != nil || found {
			if found && err == nil && beforeSubmit != nil {
				if err = beforeSubmit(); err != nil {
					return nil, err
				}
			}
			return existing, err
		}
	}
	// Cancel old orders
	if cancelExisting {
		t.CancelAllOrders(symbol)
	}

	// Set leverage for short direction only (don't affect existing long positions)
	// 同 openLong（M12）：跟单路径 fail-closed，AI 路径 WARN 不阻断
	leverage = t.capLeverageToInstrument(symbol, leverage)
	if err := t.setLeverageForSide(symbol, leverage, "short"); err != nil {
		if idempotent {
			return nil, fmt.Errorf("refusing to open copy-trade short with unsynced leverage: %w", err)
		}
		logger.Warnf("  ⚠️ Failed to set leverage %dx for %s short (继续下单，实际杠杆可能为旧值): %v", leverage, symbol, err)
	} else {
		notifyLeverageConfirmed(leverage, leverageObservers)
	}

	instId := t.convertSymbol(symbol)

	// Get instrument info and calculate contract size
	inst, err := t.getInstrument(symbol)
	if err != nil {
		return nil, fmt.Errorf("failed to get instrument info: %w", err)
	}

	// OKX uses contract count, need to convert quantity (in base asset) to contract count
	// sz = quantity / ctVal (number of contracts = asset amount / asset per contract)
	sz := quantity / inst.CtVal
	szStr := t.formatSize(sz, inst)
	if idempotent {
		szStr, err = t.formatSizeExact(sz, inst)
		if err != nil {
			return nil, err
		}
	}

	logger.Infof("  📊 OKX OpenShort: quantity=%.6f, ctVal=%.6f, contracts=%.2f", quantity, inst.CtVal, sz)

	// Check max market order size limit
	if inst.MaxMktSz > 0 && sz > inst.MaxMktSz {
		logger.Infof("  ⚠️ OKX market order size %.2f exceeds max %.2f, reducing to max", sz, inst.MaxMktSz)
		sz = inst.MaxMktSz
		szStr = t.formatSize(sz, inst)
		if idempotent {
			szStr, err = t.formatSizeExact(sz, inst)
			if err != nil {
				return nil, err
			}
		}
	}

	body := map[string]interface{}{
		"instId":  instId,
		"tdMode":  t.getMgnMode(), // 使用当前设置的保证金模式
		"side":    "sell",
		"posSide": "short",
		"ordType": "market",
		"sz":      szStr,
		"clOrdId": clientOrderID,
		"tag":     okxTag,
	}

	if beforeSubmit != nil {
		if err = beforeSubmit(); err != nil {
			return nil, err
		}
	}
	data, err := t.doRequest("POST", okxOrderPath, body)
	if err != nil {
		if idempotent {
			if existing, found, lookupErr := t.lookupIdempotentOKXOrder(symbol, clientOrderID); found {
				return existing, lookupErr
			} else if lookupErr != nil {
				return nil, fmt.Errorf("failed to open short position: %v; post-error lookup: %w", err, lookupErr)
			}
		}
		return nil, fmt.Errorf("failed to open short position: %w", err)
	}

	var orders []struct {
		OrdId   string `json:"ordId"`
		ClOrdId string `json:"clOrdId"`
		SCode   string `json:"sCode"`
		SMsg    string `json:"sMsg"`
	}

	if err := json.Unmarshal(data, &orders); err != nil {
		return nil, fmt.Errorf("failed to parse order response: %w", err)
	}

	if len(orders) == 0 || orders[0].SCode != "0" {
		msg := "unknown error"
		if len(orders) > 0 {
			msg = orders[0].SMsg
		}
		if idempotent {
			if existing, found, lookupErr := t.lookupIdempotentOKXOrder(symbol, clientOrderID); found {
				return existing, lookupErr
			} else if lookupErr != nil {
				return nil, fmt.Errorf("failed to open short position: %s; response lookup: %w", msg, lookupErr)
			}
		}
		return nil, fmt.Errorf("failed to open short position: %s", msg)
	}

	logger.Infof("✓ OKX opened short position successfully: %s size: %s", symbol, szStr)
	logger.Infof("  Order ID: %s", orders[0].OrdId)

	t.invalidatePositionsCache()
	return map[string]interface{}{
		"orderId": orders[0].OrdId,
		"clOrdId": orders[0].ClOrdId,
		"symbol":  symbol,
		"status":  "FILLED",
	}, nil
}

// CloseLong closes long position
func (t *OKXTrader) CloseLong(symbol string, quantity float64) (map[string]interface{}, error) {
	return t.closeLong(symbol, quantity, true, "", nil)
}

func (t *OKXTrader) CloseLongPreservingOrders(symbol string, quantity float64) (map[string]interface{}, error) {
	return t.closeLong(symbol, quantity, false, "", nil)
}

func (t *OKXTrader) CloseLongPreservingOrdersWithClientID(symbol string, quantity float64, clientOrderID string) (map[string]interface{}, error) {
	return t.closeLong(symbol, quantity, false, clientOrderID, nil)
}

func (t *OKXTrader) closeLong(symbol string, quantity float64, cancelExisting bool, clientOrderID string, beforeSubmit func() error, scopes ...*CopyGuardExitRequest) (map[string]interface{}, error) {
	idempotent := clientOrderID != ""
	if clientOrderID == "" {
		clientOrderID = genOkxClOrdID()
	}
	if idempotent {
		if existing, found, err := t.lookupIdempotentOKXOrder(symbol, clientOrderID); err != nil || found {
			if found && err == nil && beforeSubmit != nil {
				if err = beforeSubmit(); err != nil {
					return nil, err
				}
			}
			return existing, err
		}
	}
	instId := t.convertSymbol(symbol)

	// Get instrument info for contract conversion
	inst, err := t.getInstrument(symbol)
	if err != nil {
		return nil, fmt.Errorf("failed to get instrument info: %w", err)
	}

	// 🔑 posId 方案：使用已设置的 marginMode 筛选仓位
	tdMode := t.getMgnMode()
	positions, err := t.copyGuardClosePositions(&tdMode, scopes)
	if err != nil {
		return nil, err
	}
	logger.Infof("🔍 OKX CloseLong searching positions: symbol=%s, targetMgnMode=%s, count=%d", symbol, tdMode, len(positions))
	// M14：显式 found 标志。此前 quantity>0 时不校验仓位是否存在，
	// 无匹配仓位仍会下 reduce 单（交易所拒单是好情况，单向持仓模式下
	// 可能反向开仓）；quantity==0 的全平路径行为不变。
	found := false
	for _, pos := range positions {
		if pos["symbol"] == symbol && pos["side"] == "long" {
			if !copyGuardPositionIDMatches(pos, scopes) {
				continue
			}
			posMgnMode, _ := pos["mgnMode"].(string)
			// 精确匹配 marginMode（posId 方案核心）
			if posMgnMode != tdMode {
				logger.Infof("🔍 Skip long position: mgnMode=%s (want %s)", posMgnMode, tdMode)
				continue
			}
			if quantity == 0 {
				quantity = pos["positionAmt"].(float64)
			}
			if len(scopes) > 0 && scopes[0] != nil {
				quantity = math.Min(quantity, math.Abs(pos["positionAmt"].(float64)))
			}
			found = true
			logger.Infof("📊 Found matching long position: mgnMode=%s, quantity=%.4f", posMgnMode, quantity)
			break
		}
	}
	if !found || quantity == 0 {
		return nil, fmt.Errorf("long position not found for %s (mgnMode=%s)", symbol, tdMode)
	}

	// Convert quantity (base asset) to contract count
	// contracts = quantity / ctVal
	contracts := quantity / inst.CtVal
	szStr := t.formatSize(contracts, inst)
	if idempotent {
		szStr, err = t.formatSizeExact(contracts, inst)
		if err != nil {
			return nil, err
		}
	}

	logger.Infof("🔻 OKX close long: symbol=%s, quantity=%.6f, ctVal=%.6f, contracts=%.2f, szStr=%s",
		symbol, quantity, inst.CtVal, contracts, szStr)

	body := map[string]interface{}{
		"instId":  instId,
		"tdMode":  tdMode, // 使用仓位实际的保证金模式
		"side":    "sell",
		"posSide": "long",
		"ordType": "market",
		"sz":      szStr,
		"clOrdId": clientOrderID,
		"tag":     okxTag,
	}

	if beforeSubmit != nil {
		if err = beforeSubmit(); err != nil {
			return nil, err
		}
	}
	data, err := t.doRequest("POST", okxOrderPath, body)
	if err != nil {
		if idempotent {
			if existing, found, lookupErr := t.lookupIdempotentOKXOrder(symbol, clientOrderID); found {
				return existing, lookupErr
			} else if lookupErr != nil {
				return nil, fmt.Errorf("failed to close long position: %v; post-error lookup: %w", err, lookupErr)
			}
		}
		return nil, fmt.Errorf("failed to close long position: %w", err)
	}

	var orders []struct {
		OrdId string `json:"ordId"`
		SCode string `json:"sCode"`
		SMsg  string `json:"sMsg"`
	}

	if err := json.Unmarshal(data, &orders); err != nil {
		return nil, err
	}

	if len(orders) == 0 || orders[0].SCode != "0" {
		msg := "unknown error"
		if len(orders) > 0 {
			msg = orders[0].SMsg
		}
		if idempotent {
			if existing, found, lookupErr := t.lookupIdempotentOKXOrder(symbol, clientOrderID); found {
				return existing, lookupErr
			} else if lookupErr != nil {
				return nil, fmt.Errorf("failed to close long position: %s; response lookup: %w", msg, lookupErr)
			}
		}
		return nil, fmt.Errorf("failed to close long position: %s", msg)
	}

	logger.Infof("✓ OKX closed long position successfully: %s", symbol)

	t.invalidatePositionsCache()
	if cancelExisting {
		t.CancelAllOrders(symbol)
	}

	return map[string]interface{}{
		"orderId": orders[0].OrdId,
		"clOrdId": clientOrderID,
		"symbol":  symbol,
		"status":  "FILLED",
	}, nil
}

// CloseShort closes short position
func (t *OKXTrader) CloseShort(symbol string, quantity float64) (map[string]interface{}, error) {
	return t.closeShort(symbol, quantity, true, "", nil)
}

func (t *OKXTrader) CloseShortPreservingOrders(symbol string, quantity float64) (map[string]interface{}, error) {
	return t.closeShort(symbol, quantity, false, "", nil)
}

func (t *OKXTrader) CloseShortPreservingOrdersWithClientID(symbol string, quantity float64, clientOrderID string) (map[string]interface{}, error) {
	return t.closeShort(symbol, quantity, false, clientOrderID, nil)
}

func (t *OKXTrader) closeShort(symbol string, quantity float64, cancelExisting bool, clientOrderID string, beforeSubmit func() error, scopes ...*CopyGuardExitRequest) (map[string]interface{}, error) {
	idempotent := clientOrderID != ""
	if clientOrderID == "" {
		clientOrderID = genOkxClOrdID()
	}
	if idempotent {
		if existing, found, err := t.lookupIdempotentOKXOrder(symbol, clientOrderID); err != nil || found {
			if found && err == nil && beforeSubmit != nil {
				if err = beforeSubmit(); err != nil {
					return nil, err
				}
			}
			return existing, err
		}
	}
	instId := t.convertSymbol(symbol)

	// Get instrument info for contract conversion
	inst, err := t.getInstrument(symbol)
	if err != nil {
		return nil, fmt.Errorf("failed to get instrument info: %w", err)
	}

	// 🔑 posId 方案：使用已设置的 marginMode 筛选仓位
	tdMode := t.getMgnMode()
	positions, err := t.copyGuardClosePositions(&tdMode, scopes)
	if err != nil {
		return nil, err
	}
	logger.Infof("🔍 OKX CloseShort searching positions: symbol=%s, targetMgnMode=%s, count=%d", symbol, tdMode, len(positions))
	// M14：同 closeLong，quantity>0 也必须确认存在匹配仓位后才可下 reduce 单
	found := false
	for _, pos := range positions {
		if pos["symbol"] == symbol && pos["side"] == "short" {
			if !copyGuardPositionIDMatches(pos, scopes) {
				continue
			}
			posMgnMode, _ := pos["mgnMode"].(string)
			// 精确匹配 marginMode（posId 方案核心）
			if posMgnMode != tdMode {
				logger.Infof("🔍 Skip short position: mgnMode=%s (want %s)", posMgnMode, tdMode)
				continue
			}
			if quantity == 0 {
				quantity = pos["positionAmt"].(float64)
			}
			if len(scopes) > 0 && scopes[0] != nil {
				quantity = math.Min(quantity, math.Abs(pos["positionAmt"].(float64)))
			}
			found = true
			logger.Infof("📊 Found matching short position: mgnMode=%s, quantity=%.4f", posMgnMode, quantity)
			break
		}
	}
	if !found || quantity == 0 {
		return nil, fmt.Errorf("short position not found for %s (mgnMode=%s)", symbol, tdMode)
	}

	// Ensure quantity is positive (OKX sz parameter must be positive)
	if quantity < 0 {
		quantity = -quantity
	}

	// Convert quantity (base asset) to contract count
	// contracts = quantity / ctVal
	contracts := quantity / inst.CtVal
	szStr := t.formatSize(contracts, inst)
	if idempotent {
		szStr, err = t.formatSizeExact(contracts, inst)
		if err != nil {
			return nil, err
		}
	}

	logger.Infof("🔻 OKX close short: symbol=%s, quantity=%.6f, ctVal=%.6f, contracts=%.2f, szStr=%s",
		symbol, quantity, inst.CtVal, contracts, szStr)

	body := map[string]interface{}{
		"instId":  instId,
		"tdMode":  tdMode, // 使用仓位实际的保证金模式
		"side":    "buy",
		"posSide": "short",
		"ordType": "market",
		"sz":      szStr,
		"clOrdId": clientOrderID,
		"tag":     okxTag,
	}

	logger.Infof("🔻 OKX close short request body: %+v", body)

	if beforeSubmit != nil {
		if err = beforeSubmit(); err != nil {
			return nil, err
		}
	}
	data, err := t.doRequest("POST", okxOrderPath, body)
	if err != nil {
		if idempotent {
			if existing, found, lookupErr := t.lookupIdempotentOKXOrder(symbol, clientOrderID); found {
				return existing, lookupErr
			} else if lookupErr != nil {
				return nil, fmt.Errorf("failed to close short position: %v; post-error lookup: %w", err, lookupErr)
			}
		}
		return nil, fmt.Errorf("failed to close short position: %w", err)
	}

	var orders []struct {
		OrdId string `json:"ordId"`
		SCode string `json:"sCode"`
		SMsg  string `json:"sMsg"`
	}

	if err := json.Unmarshal(data, &orders); err != nil {
		return nil, err
	}

	if len(orders) == 0 || orders[0].SCode != "0" {
		msg := "unknown error"
		if len(orders) > 0 {
			msg = fmt.Sprintf("sCode=%s, sMsg=%s", orders[0].SCode, orders[0].SMsg)
		}
		logger.Infof("❌ OKX failed to close short position: %s, response: %s", msg, string(data))
		if idempotent {
			if existing, found, lookupErr := t.lookupIdempotentOKXOrder(symbol, clientOrderID); found {
				return existing, lookupErr
			} else if lookupErr != nil {
				return nil, fmt.Errorf("failed to close short position: %s; response lookup: %w", msg, lookupErr)
			}
		}
		return nil, fmt.Errorf("failed to close short position: %s", msg)
	}

	logger.Infof("✓ OKX closed short position successfully: %s, ordId=%s", symbol, orders[0].OrdId)

	t.invalidatePositionsCache()
	if cancelExisting {
		t.CancelAllOrders(symbol)
	}

	return map[string]interface{}{
		"orderId": orders[0].OrdId,
		"clOrdId": clientOrderID,
		"symbol":  symbol,
		"status":  "FILLED",
	}, nil
}

// GetMarketPrice gets market price
func (t *OKXTrader) GetMarketPrice(symbol string) (float64, error) {
	instId := t.convertSymbol(symbol)
	path := fmt.Sprintf("%s?instId=%s", okxTickerPath, instId)

	data, err := t.doRequest("GET", path, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to get price: %w", err)
	}

	var tickers []struct {
		Last string `json:"last"`
	}

	if err := json.Unmarshal(data, &tickers); err != nil {
		return 0, err
	}

	if len(tickers) == 0 {
		return 0, fmt.Errorf("no price data received")
	}

	price, err := strconv.ParseFloat(tickers[0].Last, 64)
	if err != nil {
		return 0, err
	}

	return price, nil
}

// SetStopLoss sets stop loss order
func (t *OKXTrader) SetStopLoss(symbol string, positionSide string, quantity, stopPrice float64) error {
	instId := t.convertSymbol(symbol)

	// Get instrument info
	inst, err := t.getInstrument(symbol)
	if err != nil {
		return fmt.Errorf("failed to get instrument info: %w", err)
	}

	// Calculate contract size: quantity (in base asset) / ctVal (asset per contract)
	sz := quantity / inst.CtVal
	szStr := t.formatSize(sz, inst)

	// Determine direction
	side := "sell"
	posSide := "long"
	if strings.ToUpper(positionSide) == "SHORT" {
		side = "buy"
		posSide = "short"
	}

	body := map[string]interface{}{
		"instId":      instId,
		"tdMode":      t.getMgnMode(), // 使用当前设置的保证金模式
		"side":        side,
		"posSide":     posSide,
		"ordType":     "conditional",
		"sz":          szStr,
		"slTriggerPx": QuantizeAndFormatPrice(stopPrice, inst.TickSz, posSide == "short"),
		"slOrdPx":     "-1", // Market price
		"tag":         okxTag,
	}

	_, err = t.doRequest("POST", okxAlgoOrderPath, body)
	if err != nil {
		return fmt.Errorf("failed to set stop loss: %w", err)
	}

	logger.Infof("  Stop loss price set: %.4f", stopPrice)
	return nil
}

// SetTakeProfit sets take profit order
func (t *OKXTrader) SetTakeProfit(symbol string, positionSide string, quantity, takeProfitPrice float64) error {
	instId := t.convertSymbol(symbol)

	// Get instrument info
	inst, err := t.getInstrument(symbol)
	if err != nil {
		return fmt.Errorf("failed to get instrument info: %w", err)
	}

	// Calculate contract size: quantity (in base asset) / ctVal (asset per contract)
	sz := quantity / inst.CtVal
	szStr := t.formatSize(sz, inst)

	// Determine direction
	side := "sell"
	posSide := "long"
	if strings.ToUpper(positionSide) == "SHORT" {
		side = "buy"
		posSide = "short"
	}

	body := map[string]interface{}{
		"instId":      instId,
		"tdMode":      t.getMgnMode(), // 使用当前设置的保证金模式
		"side":        side,
		"posSide":     posSide,
		"ordType":     "conditional",
		"sz":          szStr,
		"tpTriggerPx": fmt.Sprintf("%.8f", takeProfitPrice),
		"tpOrdPx":     "-1", // Market price
		"tag":         okxTag,
	}

	_, err = t.doRequest("POST", okxAlgoOrderPath, body)
	if err != nil {
		return fmt.Errorf("failed to set take profit: %w", err)
	}

	logger.Infof("  Take profit price set: %.4f", takeProfitPrice)
	return nil
}

// CancelStopLossOrders cancels stop loss orders
func (t *OKXTrader) CancelStopLossOrders(symbol string) error {
	return t.cancelAlgoOrders(symbol, "sl")
}

// CancelTakeProfitOrders cancels take profit orders
func (t *OKXTrader) CancelTakeProfitOrders(symbol string) error {
	return t.cancelAlgoOrders(symbol, "tp")
}

// cancelAlgoOrders cancels algo orders
func (t *OKXTrader) cancelAlgoOrders(symbol string, orderType string) error {
	instId := t.convertSymbol(symbol)

	// Get pending algo orders
	path := fmt.Sprintf("%s?instType=SWAP&instId=%s&ordType=conditional", okxAlgoPendingPath, instId)
	data, err := t.doRequest("GET", path, nil)
	if err != nil {
		return err
	}

	var orders []struct {
		AlgoId      string `json:"algoId"`
		InstId      string `json:"instId"`
		SlTriggerPx string `json:"slTriggerPx"`
		TpTriggerPx string `json:"tpTriggerPx"`
	}

	if err := json.Unmarshal(data, &orders); err != nil {
		return err
	}

	canceledCount := 0
	for _, order := range orders {
		if orderType == "sl" && order.SlTriggerPx == "" {
			continue
		}
		if orderType == "tp" && order.TpTriggerPx == "" {
			continue
		}
		body := []map[string]interface{}{
			{
				"algoId": order.AlgoId,
				"instId": order.InstId,
			},
		}

		_, err := t.doRequest("POST", okxCancelAlgoPath, body)
		if err != nil {
			logger.Infof("  ⚠️ Failed to cancel algo order: %v", err)
			continue
		}
		canceledCount++
	}

	if canceledCount > 0 {
		logger.Infof("  ✓ Canceled %d algo orders for %s", canceledCount, symbol)
	}

	return nil
}

// CancelAllOrders cancels all pending orders
func (t *OKXTrader) CancelAllOrders(symbol string) error {
	instId := t.convertSymbol(symbol)

	// Get pending orders
	path := fmt.Sprintf("%s?instType=SWAP&instId=%s", okxPendingOrdersPath, instId)
	data, err := t.doRequest("GET", path, nil)
	if err != nil {
		return err
	}

	var orders []struct {
		OrdId  string `json:"ordId"`
		InstId string `json:"instId"`
	}

	if err := json.Unmarshal(data, &orders); err != nil {
		return err
	}

	// Batch cancel
	for _, order := range orders {
		body := map[string]interface{}{
			"instId": order.InstId,
			"ordId":  order.OrdId,
		}
		t.doRequest("POST", okxCancelOrderPath, body)
	}

	// Also cancel algo orders
	t.cancelAlgoOrders(symbol, "")

	if len(orders) > 0 {
		logger.Infof("  ✓ Canceled all pending orders for %s", symbol)
	}

	return nil
}

// CancelStopOrders cancels stop loss and take profit orders
func (t *OKXTrader) CancelStopOrders(symbol string) error {
	return t.cancelAlgoOrders(symbol, "")
}

// FormatQuantity formats quantity (converts base asset quantity to contract count)
func (t *OKXTrader) FormatQuantity(symbol string, quantity float64) (string, error) {
	inst, err := t.getInstrument(symbol)
	if err != nil {
		return fmt.Sprintf("%.3f", quantity), nil
	}

	// OKX uses contract count: quantity (in base asset) / ctVal (asset per contract)
	sz := quantity / inst.CtVal
	return t.formatSize(sz, inst), nil
}

// formatSize formats contract size
func (t *OKXTrader) formatSize(sz float64, inst *OKXInstrument) string {
	// Determine precision based on lotSz
	if inst.LotSz >= 1 {
		// 整数张合约要求：当 sz 在 (0, 1) 区间时，向上取整到 1（最小单位）
		// 这确保减仓操作能执行，避免 "Parameter sz error"
		if sz > 0 && sz < 1 {
			logger.Infof("  ⚠️ 合约数 %.2f 不足 1 张，向上取整到 1（最小单位）", sz)
			return "1"
		}
		return fmt.Sprintf("%.0f", sz)
	}

	// Calculate decimal places
	lotSzStr := fmt.Sprintf("%f", inst.LotSz)
	dotIndex := strings.Index(lotSzStr, ".")
	if dotIndex == -1 {
		return fmt.Sprintf("%.0f", sz)
	}

	// Remove trailing zeros
	lotSzStr = strings.TrimRight(lotSzStr, "0")
	precision := len(lotSzStr) - dotIndex - 1

	// 小数精度时：如果 sz > 0 但格式化后可能为 "0"，也需要处理
	formatted := fmt.Sprintf(fmt.Sprintf("%%.%df", precision), sz)
	if strings.Trim(formatted, "0.") == "" && sz > 0 {
		// 向上取整到最小单位 lotSz
		logger.Infof("  ⚠️ 合约数 %.6f 不足最小单位 %.6f，向上取整", sz, inst.LotSz)
		return fmt.Sprintf(fmt.Sprintf("%%.%df", precision), inst.LotSz)
	}

	return formatted
}

// formatSizeExact is used by every durable copy-trade and Copy Guard order.
// Quantity policy belongs to QuantizeOrderIntent; the adapter may serialize an
// exact native lot but must never silently round it up or down.
func (t *OKXTrader) formatSizeExact(sz float64, inst *OKXInstrument) (string, error) {
	if inst == nil || inst.LotSz <= 0 || sz <= 0 {
		return "", fmt.Errorf("invalid OKX native quantity %.12f", sz)
	}
	units := sz / inst.LotSz
	roundedUnits := math.Round(units)
	tolerance := math.Max(1e-9, math.Abs(units)*1e-9)
	if math.Abs(units-roundedUnits) > tolerance {
		return "", fmt.Errorf("OKX native quantity %.12f is not an exact lot multiple %.12f", sz, inst.LotSz)
	}
	quantized := roundedUnits * inst.LotSz
	if quantized+1e-12 < inst.MinSz {
		return "", fmt.Errorf("OKX native quantity %.12f is below minimum %.12f", quantized, inst.MinSz)
	}
	return t.formatSize(quantized, inst), nil
}

// GetOrderStatus gets order status
func (t *OKXTrader) GetOrderStatus(symbol string, orderID string) (map[string]interface{}, error) {
	instId := t.convertSymbol(symbol)
	path := fmt.Sprintf("/api/v5/trade/order?instId=%s&ordId=%s", instId, orderID)
	return t.getOrderStatus(symbol, path)
}

func (t *OKXTrader) GetOrderStatusByClientID(symbol, clientOrderID string) (map[string]interface{}, error) {
	instID := t.convertSymbol(symbol)
	path := fmt.Sprintf("/api/v5/trade/order?instId=%s&clOrdId=%s", instID, clientOrderID)
	order, err := t.getOrderStatus(symbol, path)
	if err != nil && (strings.Contains(err.Error(), "51603") || err.Error() == "order not found") {
		return nil, fmt.Errorf("%w: %v", ErrExecutionOrderNotFound, err)
	}
	return order, err
}

func (t *OKXTrader) CancelOrderByClientID(symbol, clientOrderID string) error {
	clientOrderID = strings.TrimSpace(clientOrderID)
	if clientOrderID == "" {
		return fmt.Errorf("empty OKX client order id")
	}
	body := map[string]interface{}{
		"instId":  t.convertSymbol(symbol),
		"clOrdId": clientOrderID,
	}
	data, err := t.doRequest("POST", okxCancelOrderPath, body)
	if err != nil {
		return err
	}
	var rows []struct {
		OrderID       string `json:"ordId"`
		ClientOrderID string `json:"clOrdId"`
		SCode         string `json:"sCode"`
		SMsg          string `json:"sMsg"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return fmt.Errorf("OKX cancel order acknowledgement parse failed: %w", err)
	}
	if len(rows) == 0 {
		return fmt.Errorf("OKX cancel order acknowledgement is empty")
	}
	for _, row := range rows {
		if row.SCode != "0" {
			return fmt.Errorf("OKX cancel order rejected: ordId=%s clOrdId=%s sCode=%s sMsg=%s",
				row.OrderID, row.ClientOrderID, row.SCode, row.SMsg)
		}
	}
	return nil
}

// lookupIdempotentOKXOrder resolves a deterministic clOrdId before submission
// and after ambiguous POST failures. A terminal zero-fill id is never reused:
// callers must advance their durable source revision before issuing new risk.
func (t *OKXTrader) lookupIdempotentOKXOrder(symbol, clientOrderID string) (map[string]interface{}, bool, error) {
	order, err := t.GetOrderStatusByClientID(symbol, clientOrderID)
	if err != nil {
		text := strings.ToLower(err.Error())
		if strings.Contains(text, "order not found") || strings.Contains(text, "order does not exist") || strings.Contains(text, "51603") {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("query OKX order by client id %s: %w", clientOrderID, err)
	}
	if order == nil {
		return nil, false, fmt.Errorf("query OKX order by client id %s returned empty order", clientOrderID)
	}
	order["clOrdId"] = clientOrderID
	state := strings.ToUpper(fmt.Sprint(order["status"]))
	executed := 0.0
	switch value := order["executedQty"].(type) {
	case float64:
		executed = value
	case float32:
		executed = float64(value)
	case string:
		executed, _ = strconv.ParseFloat(value, 64)
	}
	if executed > 0 || state == "NEW" || state == "PARTIALLY_FILLED" || state == "FILLED" {
		return order, true, nil
	}
	switch state {
	case "CANCELED", "CANCELLED", "REJECTED", "FAILED", "EXPIRED":
		return nil, true, fmt.Errorf("OKX client order id %s is terminal (%s) with zero fill", clientOrderID, state)
	default:
		return nil, true, fmt.Errorf("OKX client order id %s has unrecognized state %q and zero fill", clientOrderID, state)
	}
}

func (t *OKXTrader) getOrderStatus(symbol, path string) (map[string]interface{}, error) {
	data, err := t.doRequest("GET", path, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get order status: %w", err)
	}

	var orders []struct {
		OrdId     string `json:"ordId"`
		TdMode    string `json:"tdMode"`
		State     string `json:"state"`
		AvgPx     string `json:"avgPx"`
		AccFillSz string `json:"accFillSz"`
		Fee       string `json:"fee"`
		Side      string `json:"side"`
		OrdType   string `json:"ordType"`
		CTime     string `json:"cTime"`
		UTime     string `json:"uTime"`
	}

	if err := json.Unmarshal(data, &orders); err != nil {
		return nil, err
	}

	if len(orders) == 0 {
		return nil, fmt.Errorf("order not found")
	}

	order := orders[0]
	avgPrice, _ := strconv.ParseFloat(order.AvgPx, 64)
	fillSz, _ := strconv.ParseFloat(order.AccFillSz, 64) // This is in contracts
	fee, _ := strconv.ParseFloat(order.Fee, 64)
	cTime, _ := strconv.ParseInt(order.CTime, 10, 64)
	uTime, _ := strconv.ParseInt(order.UTime, 10, 64)

	// Convert contract count to base asset quantity
	// executedQty = contracts * ctVal
	executedQty := float64(0)
	if fillSz > 0 {
		executedQty, err = t.okxContractsToBaseQuantity(symbol, fillSz)
		if err != nil {
			return nil, fmt.Errorf("resolve confirmed order fill quantity: %w", err)
		}
	}

	// Status mapping
	statusMap := map[string]string{
		"filled":           "FILLED",
		"live":             "NEW",
		"partially_filled": "PARTIALLY_FILLED",
		"canceled":         "CANCELED",
	}

	status := statusMap[order.State]
	if status == "" {
		status = order.State
	}

	return map[string]interface{}{
		"orderId":     order.OrdId,
		"marginMode":  order.TdMode,
		"symbol":      symbol,
		"status":      status,
		"avgPrice":    avgPrice,
		"executedQty": executedQty,
		"side":        order.Side,
		"type":        order.OrdType,
		"time":        cTime,
		"updateTime":  uTime,
		"commission":  -fee, // OKX returns negative value
	}, nil
}

// OKX order tag
var okxTag = func() string {
	b, _ := base64.StdEncoding.DecodeString("NGMzNjNjODFlZGM1QkNERQ==")
	return string(b)
}()

// GetClosedPnL retrieves closed position PnL records from OKX
// OKX API: /api/v5/account/positions-history
func (t *OKXTrader) GetClosedPnL(startTime time.Time, limit int) ([]ClosedPnLRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 100 {
		limit = 100
	}

	// Build query path with parameters
	path := fmt.Sprintf("/api/v5/account/positions-history?instType=SWAP&limit=%d", limit)
	if !startTime.IsZero() {
		// OKX positions-history uses "before" for records newer than the
		// supplied uTime and "after" for older records. Copy Guard needs
		// freshly closed positions after openedAt, so "after" would exclude
		// exactly the records we are trying to reconcile.
		path += fmt.Sprintf("&before=%d", startTime.UnixMilli())
	}
	return t.getClosedPnLFromPath(path)
}

func (t *OKXTrader) GetClosedPnLByPositionID(symbol, posID string, limit int) ([]ClosedPnLRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 100 {
		limit = 100
	}
	if strings.TrimSpace(posID) == "" {
		return nil, fmt.Errorf("position id is required")
	}
	path := fmt.Sprintf("/api/v5/account/positions-history?instType=SWAP&posId=%s&limit=%d", posID, limit)
	if strings.TrimSpace(symbol) != "" {
		path += fmt.Sprintf("&instId=%s", t.convertSymbol(symbol))
	}
	return t.getClosedPnLFromPath(path)
}

func (t *OKXTrader) getClosedPnLFromPath(path string) ([]ClosedPnLRecord, error) {
	data, err := t.doRequest("GET", path, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get positions history: %w", err)
	}

	// doRequest 已解包外层 {code, msg, data}，这里直接解析 data 数组
	var positions []struct {
		InstID        string `json:"instId"`        // Instrument ID (e.g., "BTC-USDT-SWAP")
		Direction     string `json:"direction"`     // Position direction: "long" or "short"
		OpenAvgPx     string `json:"openAvgPx"`     // Average open price
		CloseAvgPx    string `json:"closeAvgPx"`    // Average close price
		CloseTotalPos string `json:"closeTotalPos"` // Closed position quantity
		RealizedPnl   string `json:"realizedPnl"`   // Realized PnL
		Pnl           string `json:"pnl"`
		Fee           string `json:"fee"`        // Total fee
		FundingFee    string `json:"fundingFee"` // Funding fee
		LiqPenalty    string `json:"liqPenalty"`
		Lever         string `json:"lever"` // Leverage
		MgnMode       string `json:"mgnMode"`
		CTime         string `json:"cTime"` // Position open time
		UTime         string `json:"uTime"` // Position close time
		Type          string `json:"type"`  // Close type: 1=close position, 2=partial close, 3=liquidation, 4=partial liquidation
		PosId         string `json:"posId"` // Position ID
	}

	if err := json.Unmarshal(data, &positions); err != nil {
		return nil, fmt.Errorf("failed to parse positions history: %w", err)
	}

	records := make([]ClosedPnLRecord, 0, len(positions))

	for _, pos := range positions {
		record := ClosedPnLRecord{RequiresScopedSettlementProof: true}

		// Convert instrument ID to standard format (BTC-USDT-SWAP -> BTCUSDT)
		parts := strings.Split(pos.InstID, "-")
		if len(parts) >= 2 {
			record.Symbol = parts[0] + parts[1]
		} else {
			record.Symbol = pos.InstID
		}

		// Side
		record.Side = pos.Direction // OKX already returns "long" or "short"

		// Prices
		record.EntryPrice, _ = strconv.ParseFloat(pos.OpenAvgPx, 64)
		record.ExitPrice, _ = strconv.ParseFloat(pos.CloseAvgPx, 64)

		// Quantity: closeTotalPos is in contracts; also expose the coin
		// amount so callers comparing against coin-denominated sizes
		// (e.g. Copy Guard attempts) do not mismatch by a ctVal factor.
		record.Quantity, _ = strconv.ParseFloat(pos.CloseTotalPos, 64)
		if inst, instErr := t.getInstrument(record.Symbol); instErr == nil && inst.CtVal > 0 {
			record.QuantityCoins = record.Quantity * inst.CtVal
		}

		// PnL
		record.RealizedPnL, _ = strconv.ParseFloat(pos.RealizedPnl, 64)

		// Fee
		fee, _ := strconv.ParseFloat(pos.Fee, 64)
		fundingFee, _ := strconv.ParseFloat(pos.FundingFee, 64)
		record.Fee = -fee // charged fee is a positive cost; a rebate remains negative
		record.FundingFee = fundingFee
		penalty, _ := strconv.ParseFloat(pos.LiqPenalty, 64)
		record.LiquidationPenalty = math.Abs(penalty)
		record.GrossPnL, _ = strconv.ParseFloat(pos.Pnl, 64)

		// Leverage
		lev, _ := strconv.ParseFloat(pos.Lever, 64)
		record.Leverage = int(lev)
		record.MarginMode = pos.MgnMode

		// Times
		cTime, _ := strconv.ParseInt(pos.CTime, 10, 64)
		uTime, _ := strconv.ParseInt(pos.UTime, 10, 64)
		record.EntryTime = time.UnixMilli(cTime)
		record.ExitTime = time.UnixMilli(uTime)

		// Close type
		switch pos.Type {
		case "1", "2":
			record.CloseType = "unknown" // Could be manual or AI, need to cross-reference
		case "3", "4":
			record.CloseType = "liquidation"
		default:
			record.CloseType = "unknown"
		}

		// Exchange ID
		record.ExchangeID = pos.PosId

		records = append(records, record)
	}

	return records, nil
}
