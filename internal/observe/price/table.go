// Package price resolves effective-dated token prices without making routing or admission decisions.
package price

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

// Table owns an immutable snapshot. Rates are micro-USD per million tokens, not dollars per million.
type Table struct {
	rows []meter.PriceRow
}

// NewTable copies caller-validated USD rows; use LoadJSON to validate untrusted rows.
func NewTable(rows []meter.PriceRow) *Table {
	copyRows := append([]meter.PriceRow(nil), rows...)
	for i := range copyRows {
		copyRows[i].Provider = providerKey(copyRows[i].Provider)
		copyRows[i].Model = modelKey(copyRows[i].Model)
		copyRows[i].EffectiveFrom = copyRows[i].EffectiveFrom.UTC()
	}
	return &Table{rows: copyRows}
}

// LoadJSON validates a PriceRow array or versioned {schema, rows} document with RFC3339 dates.
func LoadJSON(data []byte) (*Table, error) {
	rowsJSON, err := unwrapRowsArray(data)
	if err != nil {
		return nil, err
	}
	rows, err := decodeRows(rowsJSON)
	if err != nil {
		return nil, err
	}
	t := NewTable(rows)
	type rowKey struct {
		provider, model string
		at              time.Time
	}
	seen := make(map[rowKey]bool, len(rows))
	for i, row := range t.rows {
		if err := validateRow(row); err != nil {
			return nil, fmt.Errorf("price row %d: %w", i+1, err)
		}
		key := rowKey{row.Provider, row.Model, row.EffectiveFrom}
		if seen[key] {
			return nil, fmt.Errorf("price row %d: duplicate provider/model/effective date", i+1)
		}
		seen[key] = true
	}
	return t, nil
}

func unwrapRowsArray(data []byte) ([]byte, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || !json.Valid(data) {
		return nil, errors.New("price table: invalid JSON")
	}
	if data[0] == '[' {
		return data, nil
	}
	if data[0] != '{' {
		return nil, errors.New("price table: expected a JSON array or object")
	}
	var doc struct {
		Schema int             `json:"schema"`
		Rows   json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("price table: %w", err)
	}
	if doc.Schema != 0 && doc.Schema != 1 {
		return nil, fmt.Errorf("price table: unsupported schema %d", doc.Schema)
	}
	rows := bytes.TrimSpace(doc.Rows)
	if len(rows) == 0 || rows[0] != '[' {
		return nil, errors.New("price table: expected rows array")
	}
	return rows, nil
}

// Lookup prefers a provider-specific row over a wildcard, then the latest EffectiveFrom <= at.
func (t *Table) Lookup(provider, model string, at time.Time) (meter.PriceRow, bool) {
	if t == nil {
		return meter.PriceRow{}, false
	}
	model = modelKey(model)
	for _, candidate := range []string{providerKey(provider), ""} {
		if row, ok := t.lookupRow(candidate, model, at); ok {
			return row, true
		}
	}
	return meter.PriceRow{}, false
}

// Equal-date rows supplied through NewTable use the last declaration.
func (t *Table) lookupRow(provider, model string, at time.Time) (meter.PriceRow, bool) {
	var chosen meter.PriceRow
	found := false
	for _, row := range t.rows {
		if row.Provider != provider || row.Model != model || row.EffectiveFrom.After(at) {
			continue
		}
		if !found || !row.EffectiveFrom.Before(chosen.EffectiveFrom) {
			chosen, found = row, true
		}
	}
	return chosen, found
}

// ComputeSpend prices through PriceRow.Spend, so only api billing is charged and every other kind carries shadow.
func (t *Table) ComputeSpend(provider, model string, billing meter.Billing, u meter.Usage, at time.Time) meter.Spend {
	if !billing.Valid() {
		billing = meter.BillingUnknown
	}
	row, ok := t.Lookup(provider, model, at)
	if !ok {
		// An estimate with no PriceRef distinguishes missing prices from genuinely zero-cost usage such as free.
		return meter.Spend{Billing: billing, Estimated: !u.IsZero() && billing != meter.BillingFree}
	}
	ref := "table:" + row.Provider + "/" + row.Model + "@" + row.EffectiveFrom.Format(meter.DayLayout)
	if tier, ok := row.TierFor(u); ok {
		ref += "#>" + strconv.FormatInt(tier.AbovePromptTokens, 10)
	}
	return row.Spend(u, billing, ref)
}

// Reject explicit nulls and absent required rates before JSON's integer zero values can hide a missing price.
func decodeRows(data []byte) ([]meter.PriceRow, error) {
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("price table: %w", err)
	}
	for i, row := range raw {
		if row["input"] == nil || row["output"] == nil {
			return nil, fmt.Errorf("price row %d: input and output rates are required", i+1)
		}
		for _, value := range row {
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, fmt.Errorf("price row %d: null fields are not prices", i+1)
			}
		}
	}
	var rows []meter.PriceRow
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&rows); err != nil {
		return nil, fmt.Errorf("price table: %w", err)
	}
	return rows, nil
}

func validateRow(row meter.PriceRow) error {
	if row.Model == "" {
		return errors.New("model must not be empty")
	}
	if row.Currency != "" && row.Currency != "USD" {
		return errors.New("currency must be USD")
	}
	for _, rate := range []meter.MicroUSD{row.InputPerMTok, row.OutputPerMTok, row.CacheReadPerMTok,
		row.CacheWritePerMTok, row.ReasoningPerMTok} {
		if rate < 0 {
			return errors.New("rates must not be negative")
		}
	}
	return validateTiers(row.Tiers)
}

func validateTiers(tiers []meter.PriceTier) error {
	var prev int64
	for _, t := range tiers {
		if t.AbovePromptTokens <= prev {
			return errors.New("tiers must have ascending above_prompt_tokens greater than 0")
		}
		prev = t.AbovePromptTokens
		for _, rate := range []meter.MicroUSD{t.InputPerMTok, t.OutputPerMTok, t.CacheReadPerMTok,
			t.CacheWritePerMTok, t.ReasoningPerMTok} {
			if rate < 0 {
				return errors.New("tier rates must not be negative")
			}
		}
	}
	return nil
}

func providerKey(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

// modelKey removes route spelling ("<provider>:" and "<agent>@<login>/") only: a vendor namespace such as
// "team/model" is part of the model, and two namespaces may carry different rates.
func modelKey(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(model, ":"); i >= 0 {
		model = model[i+1:]
	}
	if target, plain, ok := strings.Cut(model, "/"); ok && strings.Contains(target, "@") {
		model = plain
	}
	model = strings.TrimPrefix(model, "databricks-")
	model = strings.TrimPrefix(model, "system.ai.")
	model = strings.NewReplacer(".", "-", "_", "-").Replace(model)
	model = strings.TrimSuffix(model, "-latest")
	if canonical, ok := aliases[model]; ok {
		return canonical
	}
	return model
}

// aliases lists only explicit spellings; an unrecognized model remains unpriced rather than borrowing a rate.
var aliases = map[string]string{
	"opus": "claude-opus-5-5", "opus-5-5": "claude-opus-5-5",
	"fable": "claude-fable-5-2", "fable-5-2": "claude-fable-5-2",
	"claude-fable-5-2-pre-efs-zdr": "claude-fable-5-2", "fable-5-2-pre-efs-zdr": "claude-fable-5-2",
	"sonnet": "claude-sonnet-5-5", "sonnet-5-5": "claude-sonnet-5-5",
	"haiku": "claude-haiku-5-5", "haiku-5-5": "claude-haiku-5-5",
	"astra": "gpt-6-astra", "gpt6-astra": "gpt-6-astra",
	"sol": "gpt-6-1-sol", "gpt6-1-sol": "gpt-6-1-sol",
	"argon": "gemini-4-argon", "gemini4-argon": "gemini-4-argon",
}
