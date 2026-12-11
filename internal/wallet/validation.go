package wallet

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"private-workspace/internal/shared"
)

const (
	UnsortedCategoryID = "wallet-category-unsorted"

	ReconciliationAllocationName      = "Reconcillation Adjustment"
	ReconciliationCategoryID          = "wallet-category-reconciliation-adjustment"
	ReconciliationCategoryName        = "Adjustment"
	ReconciliationCategorySystemKey   = "reconciliation_adjustment"
	reconciliationAllocationSortOrder = 1_000_000
)

var validAllocationTypes = map[string]bool{
	"fixed":        true,
	"flexible":     true,
	"sinking_fund": true,
	"one_off":      true,
	"subscription": true,
}

var validAdjustmentReasons = map[string]bool{
	"rounding":           true,
	"missed_transaction": true,
	"cash_variance":      true,
	"manual_correction":  true,
}

func validateMonth(value string) (string, error) {
	value = strings.TrimSpace(value)
	if !shared.ValidateMonthKey(value) {
		return "", validationError("month must use YYYY-MM")
	}
	return value, nil
}

func validateDate(value string, field string) (string, error) {
	value = strings.TrimSpace(value)
	if !shared.ValidateDateKey(value) {
		return "", validationErrorf("%s must use YYYY-MM-DD", field)
	}
	return value, nil
}

// validateDateInMonth validates a YYYY-MM-DD date and requires it to fall
// inside the wallet month monthKey (YYYY-MM).
func validateDateInMonth(value string, monthKey string, field string) (string, error) {
	date, err := validateDate(value, field)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(date, monthKey+"-") {
		return "", validationErrorf("%s must be within %s", field, monthKey)
	}
	return date, nil
}

// defaultDateForMonth is the date used when a ledger row omits one: today
// (process local time) when today falls inside monthKey, otherwise the first
// day of that month.
func defaultDateForMonth(monthKey string) string {
	today := time.Now().Format("2006-01-02")
	if strings.HasPrefix(today, monthKey+"-") {
		return today
	}
	return monthKey + "-01"
}

func normalizeAllocationType(value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	value = strings.ReplaceAll(value, " ", "_")
	value = strings.ReplaceAll(value, "-", "_")
	if !validAllocationTypes[value] {
		return "flexible"
	}
	return value
}

func normalizeAdjustmentReason(value string) (string, error) {
	value = strings.TrimSpace(strings.ToLower(value))
	value = strings.ReplaceAll(value, " ", "_")
	value = strings.ReplaceAll(value, "-", "_")
	if value == "" {
		value = "manual_correction"
	}
	if !validAdjustmentReasons[value] {
		return "", validationError("adjustment reason is invalid")
	}
	return value, nil
}

func normalizeRequiredName(value string, label string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", validationErrorf("%s is required", label)
	}
	return value, nil
}

func normalizeOptionalString(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: trimmed, Valid: true}
}

func optionalStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// parsePatchInt64 parses a non-nullable integer patch field. JSON null is
// rejected (json.Unmarshal would otherwise leave the zero value in place).
// Nullable fields use parsePatchOptionalInt instead.
func parsePatchInt64(raw json.RawMessage, field string) (int64, error) {
	if isJSONNull(raw) {
		return 0, validationErrorf("%s cannot be null", field)
	}
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, validationErrorf("%s must be an integer", field)
	}
	return value, nil
}

func parsePatchInt(raw json.RawMessage, field string) (int, error) {
	value, err := parsePatchInt64(raw, field)
	if err != nil {
		return 0, err
	}
	return int(value), nil
}

func parsePatchOptionalInt(raw json.RawMessage, field string) (*int, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	value, err := parsePatchInt(raw, field)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// parsePatchBool parses a non-nullable boolean patch field; JSON null is rejected.
func parsePatchBool(raw json.RawMessage, field string) (bool, error) {
	if isJSONNull(raw) {
		return false, validationErrorf("%s cannot be null", field)
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, validationErrorf("%s must be a boolean", field)
	}
	return value, nil
}

func parsePatchOptionalString(raw json.RawMessage, field string) (*string, error) {
	value, err := shared.ParseOptionalString(raw)
	if err != nil {
		return nil, validationErrorf("%s must be a string", field)
	}
	return optionalStringPtr(value), nil
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func intBool(value int) bool {
	return value != 0
}

func ptrInt64(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	return &value.Int64
}
