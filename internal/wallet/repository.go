package wallet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"private-workspace/internal/db"
	"private-workspace/internal/shared"
)

type Repository struct {
	db *db.DB
}

func NewRepository(database *db.DB) *Repository {
	return &Repository{db: database}
}

func (r *Repository) ListMonths(ctx context.Context) ([]Month, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, month, opening_balance_cents, wallet_balance_cents,
			status, closed_at, closed_wallet_balance_cents, created_at, updated_at
		FROM wallet_months
		ORDER BY month DESC`)
	if err != nil {
		return nil, fmt.Errorf("list wallet months: %w", err)
	}
	defer rows.Close()

	var months []Month
	for rows.Next() {
		month, err := scanMonth(rows)
		if err != nil {
			return nil, err
		}
		months = append(months, month)
	}
	if months == nil {
		months = []Month{}
	}
	return months, rows.Err()
}

func (r *Repository) ListMonthBook(ctx context.Context) ([]MonthBookRow, error) {
	months, err := r.ListMonths(ctx)
	if err != nil {
		return nil, err
	}
	book := make([]MonthBookRow, 0, len(months))
	for _, month := range months {
		_, incomeTotal, err := r.listIncomeForMonth(ctx, month.ID)
		if err != nil {
			return nil, err
		}
		incomeTransactionTotal, err := r.incomeTransactionTotal(ctx, month.ID)
		if err != nil {
			return nil, err
		}
		incomeTotal += incomeTransactionTotal
		allocations, totalReserved, spendingTotal, err := r.listAllocationSummaries(ctx, month.ID)
		if err != nil {
			return nil, err
		}
		adjustmentTotal, err := r.adjustmentTotal(ctx, month.ID)
		if err != nil {
			return nil, err
		}
		transactionCount, err := r.visibleTransactionCount(ctx, month.ID)
		if err != nil {
			return nil, err
		}
		expectedBalance := month.OpeningBalanceCents + incomeTotal - spendingTotal
		book = append(book, MonthBookRow{
			ID:                       month.ID,
			Month:                    month.Month,
			Status:                   month.Status,
			OpeningBalanceCents:      month.OpeningBalanceCents,
			WalletBalanceCents:       month.WalletBalanceCents,
			ClosedAt:                 month.ClosedAt,
			ClosedWalletBalanceCents: month.ClosedWalletBalanceCents,
			CreatedAt:                month.CreatedAt,
			UpdatedAt:                month.UpdatedAt,
			IncomeTotalCents:         incomeTotal,
			SpendingTotalCents:       spendingTotal,
			AdjustmentTotalCents:     adjustmentTotal,
			ExpectedBalanceCents:     expectedBalance,
			VarianceCents:            month.WalletBalanceCents - expectedBalance,
			TotalReservedCents:       totalReserved,
			AvailableBalanceCents:    month.WalletBalanceCents - totalReserved,
			AllocationCount:          len(allocations),
			TransactionCount:         transactionCount,
		})
	}
	return book, nil
}

func (r *Repository) CreateMonth(ctx context.Context, req CreateMonthRequest) (Month, error) {
	monthKey, err := validateMonth(req.Month)
	if err != nil {
		return Month{}, err
	}
	walletBalance := req.OpeningBalanceCents
	if req.WalletBalanceCents != nil {
		walletBalance = *req.WalletBalanceCents
	}
	now := shared.Now()
	month := Month{
		ID:                  shared.NewID(),
		Month:               monthKey,
		OpeningBalanceCents: req.OpeningBalanceCents,
		WalletBalanceCents:  walletBalance,
		Status:              "open",
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if err := r.ensureMonthDoesNotExist(ctx, month.Month); err != nil {
		return Month{}, err
	}
	incomeItems, allocations, err := r.preparedMonthRows(ctx, r.db, month, req)
	if err != nil {
		return Month{}, err
	}
	applyInitialWalletBalance(&month, req, incomeItems)
	err = r.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := insertMonth(ctx, tx, month); err != nil {
			return err
		}
		return insertPreparedMonthRows(ctx, tx, incomeItems, allocations)
	})
	if err != nil {
		return Month{}, err
	}
	return r.GetMonth(ctx, month.Month)
}

func (r *Repository) GetMonth(ctx context.Context, monthKey string) (Month, error) {
	monthKey, err := validateMonth(monthKey)
	if err != nil {
		return Month{}, err
	}
	row := r.db.QueryRowContext(ctx, `SELECT id, month, opening_balance_cents, wallet_balance_cents,
			status, closed_at, closed_wallet_balance_cents, created_at, updated_at
		FROM wallet_months
		WHERE month = ?`, monthKey)
	month, err := scanMonth(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Month{}, shared.ErrNotFound
	}
	if err != nil {
		return Month{}, err
	}
	return month, nil
}

func (r *Repository) UpdateMonth(ctx context.Context, monthKey string, patch map[string]json.RawMessage) (Month, error) {
	current, err := r.GetMonth(ctx, monthKey)
	if err != nil {
		return Month{}, err
	}
	if current.Status == "closed" {
		return Month{}, errMonthClosed()
	}
	if raw, ok := patch["opening_balance_cents"]; ok {
		previousOpening := current.OpeningBalanceCents
		current.OpeningBalanceCents, err = parsePatchInt64(raw, "opening_balance_cents")
		if err != nil {
			return Month{}, err
		}
		// wallet_balance_cents is derived from the opening balance plus every
		// ledger write (see CreateMonth), so an opening correction moves the
		// wallet balance by the same delta and leaves variance unchanged. An
		// explicit wallet_balance_cents in the same patch overrides this.
		current.WalletBalanceCents += current.OpeningBalanceCents - previousOpening
	}
	if raw, ok := patch["wallet_balance_cents"]; ok {
		current.WalletBalanceCents, err = parsePatchInt64(raw, "wallet_balance_cents")
		if err != nil {
			return Month{}, err
		}
	}
	current.UpdatedAt = shared.Now()
	result, err := r.db.ExecContext(ctx, `UPDATE wallet_months
		SET opening_balance_cents = ?, wallet_balance_cents = ?, updated_at = ?
		WHERE id = ?`,
		current.OpeningBalanceCents, current.WalletBalanceCents, current.UpdatedAt, current.ID)
	if err != nil {
		return Month{}, fmt.Errorf("update wallet month: %w", err)
	}
	if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
		return Month{}, shared.ErrNotFound
	}
	return r.GetMonth(ctx, current.Month)
}

func (r *Repository) DeleteMonth(ctx context.Context, monthKey string) error {
	month, err := r.GetMonth(ctx, monthKey)
	if err != nil {
		return err
	}
	if err := r.ensureMonthOpen(ctx, month.ID); err != nil {
		return err
	}
	result, err := r.db.ExecContext(ctx, `DELETE FROM wallet_months WHERE id = ?`, month.ID)
	if err != nil {
		return fmt.Errorf("delete wallet month: %w", err)
	}
	if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
		return shared.ErrNotFound
	}
	return nil
}

func (r *Repository) ListCategories(ctx context.Context) ([]Category, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, name, system_key, active, sort_order, created_at, updated_at
		FROM wallet_categories
		WHERE active = 1 AND `+visibleCategoryCondition("")+`
		ORDER BY sort_order ASC, name ASC`)
	if err != nil {
		return nil, fmt.Errorf("list wallet categories: %w", err)
	}
	defer rows.Close()

	var categories []Category
	for rows.Next() {
		category, err := scanCategory(rows)
		if err != nil {
			return nil, err
		}
		categories = append(categories, category)
	}
	if categories == nil {
		categories = []Category{}
	}
	return categories, rows.Err()
}

func (r *Repository) CreateIncome(ctx context.Context, monthKey string, req CreateIncomeRequest) (IncomeItem, error) {
	month, err := r.GetMonth(ctx, monthKey)
	if err != nil {
		return IncomeItem{}, err
	}
	if month.Status == "closed" {
		return IncomeItem{}, errMonthClosed()
	}
	name, err := normalizeRequiredName(req.Name, "Income name")
	if err != nil {
		return IncomeItem{}, err
	}
	if req.AmountCents < 0 {
		return IncomeItem{}, validationError("income amount must be zero or greater")
	}
	receivedDate := optionalStringPtr(req.ReceivedDate)
	if receivedDate != nil {
		date, err := validateDate(*receivedDate, "received_date")
		if err != nil {
			return IncomeItem{}, err
		}
		receivedDate = &date
	}
	appliesToMonth := strings.TrimSpace(req.AppliesToMonth)
	if appliesToMonth == "" {
		appliesToMonth = month.Month
	}
	appliesToMonth, err = validateMonth(appliesToMonth)
	if err != nil {
		return IncomeItem{}, err
	}
	now := shared.Now()
	id := shared.NewID()
	err = r.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO wallet_income_items
			(id, month_id, name, amount_cents, received_date, applies_to_month, notes, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, month.ID, name, req.AmountCents, shared.NullString(receivedDate), appliesToMonth, normalizeOptionalString(req.Notes), now, now); err != nil {
			return fmt.Errorf("create wallet income: %w", err)
		}
		return applyWalletBalanceDelta(ctx, tx, month.ID, req.AmountCents, now)
	})
	if err != nil {
		return IncomeItem{}, err
	}
	return r.GetIncome(ctx, id)
}

func (r *Repository) GetIncome(ctx context.Context, id string) (IncomeItem, error) {
	row := r.db.QueryRowContext(ctx, `SELECT id, month_id, name, amount_cents, received_date,
			applies_to_month, notes, created_at, updated_at
		FROM wallet_income_items WHERE id = ?`, id)
	item, err := scanIncome(row)
	if errors.Is(err, sql.ErrNoRows) {
		return IncomeItem{}, shared.ErrNotFound
	}
	if err != nil {
		return IncomeItem{}, err
	}
	return item, nil
}

func (r *Repository) UpdateIncome(ctx context.Context, id string, patch map[string]json.RawMessage) (IncomeItem, error) {
	current, err := r.GetIncome(ctx, id)
	if err != nil {
		return IncomeItem{}, err
	}
	if err := r.ensureMonthOpen(ctx, current.MonthID); err != nil {
		return IncomeItem{}, err
	}
	previousAmount := current.AmountCents
	if raw, ok := patch["name"]; ok {
		current.Name, err = shared.ParseRequiredString(raw)
		if err != nil || current.Name == "" {
			return IncomeItem{}, validationError("Income name is required")
		}
	}
	if raw, ok := patch["amount_cents"]; ok {
		current.AmountCents, err = parsePatchInt64(raw, "amount_cents")
		if err != nil {
			return IncomeItem{}, err
		}
		if current.AmountCents < 0 {
			return IncomeItem{}, validationError("income amount must be zero or greater")
		}
	}
	if raw, ok := patch["received_date"]; ok {
		current.ReceivedDate, err = parsePatchOptionalString(raw, "received_date")
		if err != nil {
			return IncomeItem{}, err
		}
		if current.ReceivedDate != nil {
			date, err := validateDate(*current.ReceivedDate, "received_date")
			if err != nil {
				return IncomeItem{}, err
			}
			current.ReceivedDate = &date
		}
	}
	if raw, ok := patch["applies_to_month"]; ok {
		current.AppliesToMonth, err = shared.ParseRequiredString(raw)
		if err != nil {
			return IncomeItem{}, err
		}
		current.AppliesToMonth, err = validateMonth(current.AppliesToMonth)
		if err != nil {
			return IncomeItem{}, err
		}
	}
	if raw, ok := patch["notes"]; ok {
		current.Notes, err = parsePatchOptionalString(raw, "notes")
		if err != nil {
			return IncomeItem{}, err
		}
	}
	current.UpdatedAt = shared.Now()
	err = r.db.Tx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE wallet_income_items
			SET name = ?, amount_cents = ?, received_date = ?, applies_to_month = ?, notes = ?, updated_at = ?
			WHERE id = ?`,
			current.Name, current.AmountCents, shared.NullString(current.ReceivedDate), current.AppliesToMonth,
			shared.NullString(current.Notes), current.UpdatedAt, id)
		if err != nil {
			return fmt.Errorf("update wallet income: %w", err)
		}
		if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
			return shared.ErrNotFound
		}
		return applyWalletBalanceDelta(ctx, tx, current.MonthID, current.AmountCents-previousAmount, current.UpdatedAt)
	})
	if err != nil {
		return IncomeItem{}, err
	}
	return r.GetIncome(ctx, id)
}

func (r *Repository) DeleteIncome(ctx context.Context, id string) error {
	item, err := r.GetIncome(ctx, id)
	if err != nil {
		return err
	}
	if err := r.ensureMonthOpen(ctx, item.MonthID); err != nil {
		return err
	}
	now := shared.Now()
	return r.db.Tx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM wallet_income_items WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("delete wallet income: %w", err)
		}
		if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
			return shared.ErrNotFound
		}
		return applyWalletBalanceDelta(ctx, tx, item.MonthID, -item.AmountCents, now)
	})
}

func (r *Repository) CreateAllocation(ctx context.Context, monthKey string, req CreateAllocationRequest) (Allocation, error) {
	month, err := r.GetMonth(ctx, monthKey)
	if err != nil {
		return Allocation{}, err
	}
	if month.Status == "closed" {
		return Allocation{}, errMonthClosed()
	}
	name, err := normalizeRequiredName(req.Name, "Allocation name")
	if err != nil {
		return Allocation{}, err
	}
	if req.BudgetedCents < 0 {
		return Allocation{}, validationError("allocation budget must be zero or greater")
	}
	active := true
	if req.Active != nil {
		active = *req.Active
	}
	allocationType := normalizeAllocationType(req.Type)
	templateID := optionalStringPtr(req.TemplateID)
	if templateID != nil {
		if err := r.ensureAllocationTemplateExists(ctx, *templateID); err != nil {
			return Allocation{}, err
		}
	}
	categoryIDs, err := r.sanitizeDefaultCategoryIDs(ctx, req.DefaultCategoryIDs)
	if err != nil {
		return Allocation{}, err
	}
	now := shared.Now()
	id := shared.NewID()
	err = r.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO wallet_allocations
			(id, month_id, template_id, name, budgeted_cents, type, carry_forward, sort_order, active, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, month.ID, shared.NullString(templateID), name, req.BudgetedCents, allocationType, boolInt(req.CarryForward),
			req.SortOrder, boolInt(active), now, now); err != nil {
			return fmt.Errorf("create wallet allocation: %w", err)
		}
		return insertAllocationDefaultCategories(ctx, tx, id, categoryIDs, now)
	})
	if err != nil {
		return Allocation{}, err
	}
	return r.GetAllocation(ctx, id)
}

func (r *Repository) GetAllocation(ctx context.Context, id string) (Allocation, error) {
	row := r.db.QueryRowContext(ctx, `SELECT id, month_id, template_id, name, budgeted_cents,
			type, carry_forward, sort_order, active, created_at, updated_at
		FROM wallet_allocations WHERE id = ?`, id)
	allocation, err := scanAllocation(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Allocation{}, shared.ErrNotFound
	}
	if err != nil {
		return Allocation{}, err
	}
	allocation.DefaultCategories, err = r.defaultCategoriesForAllocation(ctx, allocation)
	if err != nil {
		return Allocation{}, err
	}
	return allocation, nil
}

func (r *Repository) UpdateAllocation(ctx context.Context, id string, patch map[string]json.RawMessage) (Allocation, error) {
	current, err := r.GetAllocation(ctx, id)
	if err != nil {
		return Allocation{}, err
	}
	if err := r.ensureMonthOpen(ctx, current.MonthID); err != nil {
		return Allocation{}, err
	}
	if raw, ok := patch["name"]; ok {
		current.Name, err = shared.ParseRequiredString(raw)
		if err != nil || current.Name == "" {
			return Allocation{}, validationError("Allocation name is required")
		}
	}
	if raw, ok := patch["budgeted_cents"]; ok {
		current.BudgetedCents, err = parsePatchInt64(raw, "budgeted_cents")
		if err != nil {
			return Allocation{}, err
		}
		if current.BudgetedCents < 0 {
			return Allocation{}, validationError("allocation budget must be zero or greater")
		}
	}
	if raw, ok := patch["type"]; ok {
		value, err := shared.ParseRequiredString(raw)
		if err != nil {
			return Allocation{}, err
		}
		current.Type = normalizeAllocationType(value)
	}
	if raw, ok := patch["carry_forward"]; ok {
		current.CarryForward, err = parsePatchBool(raw, "carry_forward")
		if err != nil {
			return Allocation{}, err
		}
	}
	if raw, ok := patch["sort_order"]; ok {
		current.SortOrder, err = parsePatchInt(raw, "sort_order")
		if err != nil {
			return Allocation{}, err
		}
	}
	if raw, ok := patch["active"]; ok {
		current.Active, err = parsePatchBool(raw, "active")
		if err != nil {
			return Allocation{}, err
		}
	}
	current.UpdatedAt = shared.Now()
	result, err := r.db.ExecContext(ctx, `UPDATE wallet_allocations
		SET name = ?, budgeted_cents = ?, type = ?, carry_forward = ?, sort_order = ?, active = ?, updated_at = ?
		WHERE id = ?`,
		current.Name, current.BudgetedCents, current.Type, boolInt(current.CarryForward), current.SortOrder,
		boolInt(current.Active), current.UpdatedAt, id)
	if err != nil {
		return Allocation{}, fmt.Errorf("update wallet allocation: %w", err)
	}
	if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
		return Allocation{}, shared.ErrNotFound
	}
	return r.GetAllocation(ctx, id)
}

func (r *Repository) DeleteAllocation(ctx context.Context, id string) error {
	allocation, err := r.GetAllocation(ctx, id)
	if err != nil {
		return err
	}
	if err := r.ensureMonthOpen(ctx, allocation.MonthID); err != nil {
		return err
	}
	// wallet_transactions.allocation_id cascades on delete, which would drop
	// ledger rows (including split children whose parent lives elsewhere)
	// without reversing wallet_balance_cents. Refuse instead.
	return r.db.Tx(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM wallet_transactions WHERE allocation_id = ?`, id).Scan(&count); err != nil {
			return fmt.Errorf("check wallet allocation transactions: %w", err)
		}
		if count > 0 {
			return conflictError("allocation has transactions; move or delete them first")
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM wallet_allocations WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("delete wallet_allocations: %w", err)
		}
		if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
			return shared.ErrNotFound
		}
		return nil
	})
}

func (r *Repository) CreateTransaction(ctx context.Context, monthKey string, req CreateTransactionRequest) (Transaction, error) {
	month, err := r.GetMonth(ctx, monthKey)
	if err != nil {
		return Transaction{}, err
	}
	if month.Status == "closed" {
		return Transaction{}, errMonthClosed()
	}
	if err := r.ensureAllocationBelongsToMonth(ctx, req.AllocationID, month.ID); err != nil {
		return Transaction{}, err
	}
	categoryID := strings.TrimSpace(req.CategoryID)
	if categoryID == "" {
		categoryID = UnsortedCategoryID
	}
	if err := r.ensureCategoryExists(ctx, categoryID); err != nil {
		return Transaction{}, err
	}
	if req.AmountCents <= 0 {
		return Transaction{}, validationError("transaction amount must be greater than zero")
	}
	date := strings.TrimSpace(req.Date)
	if date == "" {
		date = defaultDateForMonth(month.Month)
	}
	date, err = validateDateInMonth(date, month.Month, "date")
	if err != nil {
		return Transaction{}, err
	}
	now := shared.Now()
	id := shared.NewID()
	err = r.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO wallet_transactions
			(id, month_id, allocation_id, category_id, date, amount_cents, note, rounded, kind, source, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'spend', 'manual', ?, ?)`,
			id, month.ID, strings.TrimSpace(req.AllocationID), categoryID, date, req.AmountCents,
			normalizeOptionalString(req.Note), boolInt(req.Rounded), now, now); err != nil {
			return fmt.Errorf("create wallet transaction: %w", err)
		}
		return applyWalletBalanceDelta(ctx, tx, month.ID, -req.AmountCents, now)
	})
	if err != nil {
		return Transaction{}, err
	}
	return r.GetTransaction(ctx, id)
}

func (r *Repository) GetTransaction(ctx context.Context, id string) (Transaction, error) {
	row := r.db.QueryRowContext(ctx, transactionSelectSQL()+` WHERE t.id = ?`, id)
	transaction, err := scanTransaction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Transaction{}, shared.ErrNotFound
	}
	if err != nil {
		return Transaction{}, err
	}
	return transaction, nil
}

func (r *Repository) UpdateTransaction(ctx context.Context, id string, patch map[string]json.RawMessage) (Transaction, error) {
	current, err := r.GetTransaction(ctx, id)
	if err != nil {
		return Transaction{}, err
	}
	if err := r.ensureMonthOpen(ctx, current.MonthID); err != nil {
		return Transaction{}, err
	}
	previousAmount := current.AmountCents
	hasChildren := false
	if current.ParentTransactionID == nil {
		hasChildren, err = r.transactionHasSplitChildren(ctx, current.ID)
		if err != nil {
			return Transaction{}, err
		}
	}
	balanceRelevant := (current.Kind == "spend" || current.Kind == "income") && current.ParentTransactionID == nil && !hasChildren
	if _, amountPatch := patch["amount_cents"]; amountPatch {
		if current.ParentTransactionID != nil {
			return Transaction{}, validationError("split detail amount cannot be edited")
		}
		if hasChildren {
			// Split children must always sum to the parent amount, and the
			// parent is hidden from totals, so its amount is frozen.
			return Transaction{}, validationError("split transaction amount cannot be edited")
		}
	}
	if raw, ok := patch["allocation_id"]; ok {
		current.AllocationID, err = shared.ParseRequiredString(raw)
		if err != nil || current.AllocationID == "" {
			return Transaction{}, validationError("allocation_id is required")
		}
		if err := r.ensureAllocationBelongsToMonth(ctx, current.AllocationID, current.MonthID); err != nil {
			return Transaction{}, err
		}
	}
	if raw, ok := patch["category_id"]; ok {
		current.CategoryID, err = shared.ParseRequiredString(raw)
		if err != nil || current.CategoryID == "" {
			return Transaction{}, validationError("category_id is required")
		}
		if err := r.ensureCategoryExists(ctx, current.CategoryID); err != nil {
			return Transaction{}, err
		}
	}
	if raw, ok := patch["date"]; ok {
		current.Date, err = shared.ParseRequiredString(raw)
		if err != nil {
			return Transaction{}, err
		}
		monthKey, err := r.monthKeyByID(ctx, current.MonthID)
		if err != nil {
			return Transaction{}, err
		}
		current.Date, err = validateDateInMonth(current.Date, monthKey, "date")
		if err != nil {
			return Transaction{}, err
		}
	}
	if raw, ok := patch["amount_cents"]; ok {
		current.AmountCents, err = parsePatchInt64(raw, "amount_cents")
		if err != nil {
			return Transaction{}, err
		}
		if current.AmountCents <= 0 {
			return Transaction{}, validationError("transaction amount must be greater than zero")
		}
	}
	if raw, ok := patch["note"]; ok {
		current.Note, err = parsePatchOptionalString(raw, "note")
		if err != nil {
			return Transaction{}, err
		}
	}
	if raw, ok := patch["rounded"]; ok {
		current.Rounded, err = parsePatchBool(raw, "rounded")
		if err != nil {
			return Transaction{}, err
		}
	}
	current.UpdatedAt = shared.Now()
	err = r.db.Tx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE wallet_transactions
			SET allocation_id = ?, category_id = ?, date = ?, amount_cents = ?, note = ?, rounded = ?, updated_at = ?
			WHERE id = ?`,
			current.AllocationID, current.CategoryID, current.Date, current.AmountCents, shared.NullString(current.Note),
			boolInt(current.Rounded), current.UpdatedAt, id)
		if err != nil {
			return fmt.Errorf("update wallet transaction: %w", err)
		}
		if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
			return shared.ErrNotFound
		}
		if !balanceRelevant {
			return nil
		}
		return applyWalletBalanceDelta(ctx, tx, current.MonthID, transactionEditBalanceDelta(current.Kind, previousAmount, current.AmountCents), current.UpdatedAt)
	})
	if err != nil {
		return Transaction{}, err
	}
	return r.GetTransaction(ctx, id)
}

func (r *Repository) DeleteTransaction(ctx context.Context, id string) error {
	current, err := r.GetTransaction(ctx, id)
	if err != nil {
		return err
	}
	if err := r.ensureMonthOpen(ctx, current.MonthID); err != nil {
		return err
	}
	if current.ParentTransactionID != nil {
		return validationError("split detail cannot be deleted directly")
	}
	now := shared.Now()
	return r.db.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT s.child_transaction_id, t.amount_cents
			FROM wallet_transaction_splits s
			JOIN wallet_transactions t ON t.id = s.child_transaction_id
			WHERE s.parent_transaction_id = ?`, id)
		if err != nil {
			return fmt.Errorf("list split children: %w", err)
		}
		defer rows.Close()
		var childIDs []string
		var balanceDelta int64
		for rows.Next() {
			var childID string
			var childAmount int64
			if err := rows.Scan(&childID, &childAmount); err != nil {
				return err
			}
			childIDs = append(childIDs, childID)
			balanceDelta += childAmount
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(childIDs) == 0 {
			balanceDelta = transactionDeleteBalanceDelta(current.Kind, current.AmountCents)
		}
		for _, childID := range childIDs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM wallet_transactions WHERE id = ?`, childID); err != nil {
				return fmt.Errorf("delete split child: %w", err)
			}
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM wallet_transactions WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("delete wallet_transactions: %w", err)
		}
		if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
			return shared.ErrNotFound
		}
		return applyWalletBalanceDelta(ctx, tx, current.MonthID, balanceDelta, now)
	})
}

func transactionEditBalanceDelta(kind string, previousAmount int64, currentAmount int64) int64 {
	switch kind {
	case "income":
		return currentAmount - previousAmount
	case "spend":
		return previousAmount - currentAmount
	default:
		return 0
	}
}

func transactionDeleteBalanceDelta(kind string, amount int64) int64 {
	switch kind {
	case "income":
		return -amount
	case "spend":
		return amount
	default:
		return 0
	}
}

func (r *Repository) ensureAllocationBelongsToMonth(ctx context.Context, allocationID string, monthID string) error {
	allocationID = strings.TrimSpace(allocationID)
	if allocationID == "" {
		return validationError("allocation_id is required")
	}
	var count int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM wallet_allocations WHERE id = ? AND month_id = ?`, allocationID, monthID).Scan(&count); err != nil {
		return fmt.Errorf("check wallet allocation: %w", err)
	}
	if count == 0 {
		return validationError("allocation does not belong to this wallet month")
	}
	return nil
}

func (r *Repository) ensureCategoryExists(ctx context.Context, categoryID string) error {
	var count int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM wallet_categories WHERE id = ? AND active = 1`, categoryID).Scan(&count); err != nil {
		return fmt.Errorf("check wallet category: %w", err)
	}
	if count == 0 {
		return validationError("category does not exist")
	}
	return nil
}

func (r *Repository) ensureAllocationTemplateExists(ctx context.Context, templateID string) error {
	templateID = strings.TrimSpace(templateID)
	if templateID == "" {
		return validationError("template_id is required")
	}
	var count int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM wallet_allocation_templates WHERE id = ?`, templateID).Scan(&count); err != nil {
		return fmt.Errorf("check wallet allocation template: %w", err)
	}
	if count == 0 {
		return validationError("allocation template does not exist")
	}
	return nil
}

func (r *Repository) monthKeyByID(ctx context.Context, monthID string) (string, error) {
	var monthKey string
	if err := r.db.QueryRowContext(ctx, `SELECT month FROM wallet_months WHERE id = ?`, monthID).Scan(&monthKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", shared.ErrNotFound
		}
		return "", fmt.Errorf("get wallet month key: %w", err)
	}
	return monthKey, nil
}

func (r *Repository) ensureMonthOpen(ctx context.Context, monthID string) error {
	var status string
	if err := r.db.QueryRowContext(ctx, `SELECT status FROM wallet_months WHERE id = ?`, monthID).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return shared.ErrNotFound
		}
		return fmt.Errorf("check wallet month status: %w", err)
	}
	if status == "closed" {
		return errMonthClosed()
	}
	return nil
}

func applyWalletBalanceDelta(ctx context.Context, q shared.SQLer, monthID string, delta int64, now string) error {
	if delta == 0 {
		return nil
	}
	result, err := q.ExecContext(ctx, `UPDATE wallet_months
		SET wallet_balance_cents = wallet_balance_cents + ?, updated_at = ?
		WHERE id = ?`, delta, now, monthID)
	if err != nil {
		return fmt.Errorf("update wallet balance: %w", err)
	}
	if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
		return shared.ErrNotFound
	}
	return nil
}

func deleteByID(ctx context.Context, database *db.DB, table string, id string) error {
	result, err := database.ExecContext(ctx, "DELETE FROM "+table+" WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("delete %s: %w", table, err)
	}
	if ok, err := shared.QuerySingleResult(result); err == nil && !ok {
		return shared.ErrNotFound
	}
	return nil
}

func scanMonth(scanner interface {
	Scan(dest ...any) error
}) (Month, error) {
	var month Month
	var closedAt sql.NullString
	var closedWallet sql.NullInt64
	if err := scanner.Scan(&month.ID, &month.Month, &month.OpeningBalanceCents, &month.WalletBalanceCents,
		&month.Status, &closedAt, &closedWallet, &month.CreatedAt, &month.UpdatedAt); err != nil {
		return Month{}, err
	}
	month.ClosedAt = shared.FromNullString(closedAt)
	month.ClosedWalletBalanceCents = ptrInt64(closedWallet)
	return month, nil
}

func scanIncome(scanner interface {
	Scan(dest ...any) error
}) (IncomeItem, error) {
	var item IncomeItem
	var receivedDate, notes sql.NullString
	if err := scanner.Scan(&item.ID, &item.MonthID, &item.Name, &item.AmountCents, &receivedDate,
		&item.AppliesToMonth, &notes, &item.CreatedAt, &item.UpdatedAt); err != nil {
		return IncomeItem{}, err
	}
	item.ReceivedDate = shared.FromNullString(receivedDate)
	item.Notes = shared.FromNullString(notes)
	return item, nil
}

func scanAllocation(scanner interface {
	Scan(dest ...any) error
}) (Allocation, error) {
	var allocation Allocation
	var templateID sql.NullString
	var carryForward, active int
	if err := scanner.Scan(&allocation.ID, &allocation.MonthID, &templateID, &allocation.Name,
		&allocation.BudgetedCents, &allocation.Type, &carryForward, &allocation.SortOrder, &active,
		&allocation.CreatedAt, &allocation.UpdatedAt); err != nil {
		return Allocation{}, err
	}
	allocation.TemplateID = shared.FromNullString(templateID)
	allocation.CarryForward = intBool(carryForward)
	allocation.Active = intBool(active)
	return allocation, nil
}

func scanCategory(scanner interface {
	Scan(dest ...any) error
}) (Category, error) {
	var category Category
	var systemKey sql.NullString
	var active int
	if err := scanner.Scan(&category.ID, &category.Name, &systemKey, &active, &category.SortOrder,
		&category.CreatedAt, &category.UpdatedAt); err != nil {
		return Category{}, err
	}
	category.SystemKey = shared.FromNullString(systemKey)
	category.Active = intBool(active)
	return category, nil
}

func scanTransaction(scanner interface {
	Scan(dest ...any) error
}) (Transaction, error) {
	var transaction Transaction
	var note, parent sql.NullString
	var rounded int
	if err := scanner.Scan(&transaction.ID, &transaction.MonthID, &transaction.AllocationID,
		&transaction.AllocationName, &transaction.CategoryID, &transaction.CategoryName, &transaction.Date,
		&transaction.AmountCents, &note, &rounded, &transaction.Kind, &transaction.Source, &parent,
		&transaction.SplitChildCount, &transaction.CreatedAt, &transaction.UpdatedAt); err != nil {
		return Transaction{}, err
	}
	transaction.Note = shared.FromNullString(note)
	transaction.Rounded = intBool(rounded)
	transaction.ParentTransactionID = shared.FromNullString(parent)
	if transaction.ParentTransactionID != nil {
		transaction.SplitRole = "child"
	} else if transaction.SplitChildCount > 0 {
		transaction.SplitRole = "parent"
	}
	return transaction, nil
}

func transactionSelectSQL() string {
	return `SELECT t.id, t.month_id, t.allocation_id, a.name AS allocation_name,
			t.category_id, c.name AS category_name, t.date, t.amount_cents, t.note, t.rounded,
			t.kind, t.source, t.parent_transaction_id,
			(SELECT COUNT(*) FROM wallet_transaction_splits split_count WHERE split_count.parent_transaction_id = t.id) AS split_child_count,
			t.created_at, t.updated_at
		FROM wallet_transactions t
		JOIN wallet_allocations a ON a.id = t.allocation_id
		JOIN wallet_categories c ON c.id = t.category_id`
}
