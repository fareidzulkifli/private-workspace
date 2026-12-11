package wallet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"private-workspace/internal/db"
)

func TestWalletSummaryAndTransactionReviewFlow(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{
		Month:               "2026-05",
		OpeningBalanceCents: 100000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateIncome(ctx, "2026-05", CreateIncomeRequest{
		Name:           "Salary",
		AmountCents:    500000,
		ReceivedDate:   stringPtr("2026-04-30"),
		AppliesToMonth: "2026-05",
	}); err != nil {
		t.Fatal(err)
	}
	work, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{
		Name:          "Work Expense",
		BudgetedCents: 60000,
		Type:          "flexible",
		SortOrder:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{
		Name:          "Food",
		BudgetedCents: 30000,
		Type:          "flexible",
		SortOrder:     2,
	}); err != nil {
		t.Fatal(err)
	}
	transaction, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{
		AllocationID: work.ID,
		Date:         "2026-05-10",
		AmountCents:  2000,
		Note:         stringPtr("office day"),
		Rounded:      true,
	})
	if err != nil {
		t.Fatal(err)
	}

	summary, err := repo.Summary(ctx, "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	if summary.IncomeTotalCents != 500000 {
		t.Fatalf("income total = %d", summary.IncomeTotalCents)
	}
	if summary.SpendingTotalCents != 2000 {
		t.Fatalf("spending total = %d", summary.SpendingTotalCents)
	}
	if summary.ExpectedBalanceCents != 598000 {
		t.Fatalf("expected balance = %d", summary.ExpectedBalanceCents)
	}
	if summary.VarianceCents != 0 {
		t.Fatalf("variance = %d", summary.VarianceCents)
	}
	if summary.TotalReservedCents != 88000 {
		t.Fatalf("total reserved = %d", summary.TotalReservedCents)
	}
	if summary.AvailableBalanceCents != 510000 {
		t.Fatalf("available balance = %d", summary.AvailableBalanceCents)
	}
	if summary.ReviewCounts.UnsortedCount != 1 || summary.ReviewCounts.RoundedCount != 1 {
		t.Fatalf("review counts = %#v", summary.ReviewCounts)
	}

	grabID := categoryIDByName(t, summary.Categories, "Grab")
	updated, err := repo.UpdateTransaction(ctx, transaction.ID, rawPatch(map[string]any{"category_id": grabID}))
	if err != nil {
		t.Fatal(err)
	}
	if updated.CategoryName != "Grab" {
		t.Fatalf("category after update = %q", updated.CategoryName)
	}

	summary, err = repo.Summary(ctx, "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	if summary.Allocations[0].SpentCents != 2000 || summary.Allocations[0].RemainingCents != 58000 {
		t.Fatalf("work allocation summary = %#v", summary.Allocations[0])
	}
	if summary.ReviewCounts.UnsortedCount != 0 || summary.ReviewCounts.RoundedCount != 1 {
		t.Fatalf("review counts after reclassify = %#v", summary.ReviewCounts)
	}
}

func TestWalletBalanceTracksIncomeAndTransactionDeltas(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{
		Month:               "2026-05",
		OpeningBalanceCents: 0,
		IncomeItems: []MonthPreviewIncomeItemRequest{{
			Name:           "Salary",
			AmountCents:    500000,
			AppliesToMonth: "2026-05",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	summary := mustSummary(t, repo, ctx, "2026-05")
	if summary.WalletBalanceCents != 500000 || summary.ExpectedBalanceCents != 500000 || summary.VarianceCents != 0 {
		t.Fatalf("initial summary = %#v", summary)
	}

	work, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Work Expense", BudgetedCents: 50000})
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{
		AllocationID: work.ID,
		AmountCents:  12500,
		Date:         "2026-05-10",
	})
	if err != nil {
		t.Fatal(err)
	}
	summary = mustSummary(t, repo, ctx, "2026-05")
	if summary.WalletBalanceCents != 487500 || summary.ExpectedBalanceCents != 487500 || summary.VarianceCents != 0 {
		t.Fatalf("summary after spend = %#v", summary)
	}

	if _, err := repo.UpdateMonth(ctx, "2026-05", rawPatch(map[string]any{"wallet_balance_cents": 480000})); err != nil {
		t.Fatal(err)
	}
	bonus, err := repo.CreateIncome(ctx, "2026-05", CreateIncomeRequest{
		Name:           "Bonus",
		AmountCents:    20000,
		AppliesToMonth: "2026-05",
	})
	if err != nil {
		t.Fatal(err)
	}
	summary = mustSummary(t, repo, ctx, "2026-05")
	if summary.WalletBalanceCents != 500000 || summary.ExpectedBalanceCents != 507500 || summary.VarianceCents != -7500 {
		t.Fatalf("summary after manual baseline and bonus = %#v", summary)
	}

	if _, err := repo.UpdateIncome(ctx, bonus.ID, rawPatch(map[string]any{"amount_cents": 15000})); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateTransaction(ctx, transaction.ID, rawPatch(map[string]any{"amount_cents": 10000})); err != nil {
		t.Fatal(err)
	}
	summary = mustSummary(t, repo, ctx, "2026-05")
	if summary.WalletBalanceCents != 497500 || summary.ExpectedBalanceCents != 505000 || summary.VarianceCents != -7500 {
		t.Fatalf("summary after edits = %#v", summary)
	}

	if err := repo.DeleteTransaction(ctx, transaction.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteIncome(ctx, bonus.ID); err != nil {
		t.Fatal(err)
	}
	summary = mustSummary(t, repo, ctx, "2026-05")
	if summary.WalletBalanceCents != 492500 || summary.ExpectedBalanceCents != 500000 || summary.VarianceCents != -7500 {
		t.Fatalf("summary after deletes = %#v", summary)
	}
}

func TestWalletValidation(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-13"}); err == nil {
		t.Fatal("expected invalid month error")
	}
	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-05"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Work", BudgetedCents: -1}); err == nil {
		t.Fatal("expected negative allocation error")
	}
	if _, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{AmountCents: 100}); err == nil {
		t.Fatal("expected missing allocation error")
	}
}

func TestCreateMonthFromTemplatesAndCarryForward(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	settings, err := repo.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	emergency := allocationTemplateByName(t, settings.AllocationTemplates, "Emergency Fund")
	salary := incomeTemplateByName(t, settings.IncomeTemplates, "Salary")
	if _, err := repo.UpdateAllocationTemplate(ctx, emergency.ID, rawPatch(map[string]any{
		"default_amount_cents": 10000,
		"carry_forward":        true,
		"active":               true,
	})); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateIncomeTemplate(ctx, salary.ID, rawPatch(map[string]any{
		"default_amount_cents": 500000,
		"default_day":          28,
		"active":               true,
	})); err != nil {
		t.Fatal(err)
	}

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{
		Month:               "2026-05",
		OpeningBalanceCents: 100000,
		WalletBalanceCents:  int64Ptr(600000),
		UseTemplates:        true,
		CarryForward:        true,
	}); err != nil {
		t.Fatal(err)
	}
	may, err := repo.Summary(ctx, "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	emergencyAllocation := allocationByName(t, may.Allocations, "Emergency Fund")
	if emergencyAllocation.BudgetedCents != 10000 {
		t.Fatalf("may emergency budget = %d", emergencyAllocation.BudgetedCents)
	}
	if _, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{
		AllocationID: emergencyAllocation.ID,
		Date:         "2026-05-15",
		AmountCents:  2500,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{
		Month:               "2026-06",
		OpeningBalanceCents: 597500,
		WalletBalanceCents:  int64Ptr(597500),
		UseTemplates:        true,
		CarryForward:        true,
	}); err != nil {
		t.Fatal(err)
	}
	june, err := repo.Summary(ctx, "2026-06")
	if err != nil {
		t.Fatal(err)
	}
	juneEmergency := allocationByName(t, june.Allocations, "Emergency Fund")
	if juneEmergency.BudgetedCents != 17500 {
		t.Fatalf("june emergency budget = %d", juneEmergency.BudgetedCents)
	}
	if len(june.IncomeItems) == 0 || june.IncomeItems[0].AmountCents != 500000 || june.IncomeItems[0].ReceivedDate == nil || *june.IncomeItems[0].ReceivedDate != "2026-06-28" {
		t.Fatalf("june income items = %#v", june.IncomeItems)
	}
	juneWork := allocationByName(t, june.Allocations, "Work Expense")
	if categoryIDByName(t, juneWork.DefaultCategories, "Office Supplies") != "wallet-category-office-supplies" {
		t.Fatalf("work defaults = %#v", juneWork.DefaultCategories)
	}
}

func TestPreviewMonthFromTemplatesAndConfirmReviewedRows(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	settings, err := repo.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	workTemplate := allocationTemplateByName(t, settings.AllocationTemplates, "Work Expense")
	if categoryIDByName(t, workTemplate.DefaultCategories, "Office Supplies") != "wallet-category-office-supplies" {
		t.Fatalf("work template defaults = %#v", workTemplate.DefaultCategories)
	}
	salary := incomeTemplateByName(t, settings.IncomeTemplates, "Salary")
	if _, err := repo.UpdateIncomeTemplate(ctx, salary.ID, rawPatch(map[string]any{
		"default_amount_cents": 500000,
		"default_day":          25,
		"active":               true,
	})); err != nil {
		t.Fatal(err)
	}

	preview, err := repo.PreviewMonth(ctx, CreateMonthRequest{
		Month:               "2026-07",
		OpeningBalanceCents: 125000,
		WalletBalanceCents:  int64Ptr(125000),
		UseTemplates:        true,
		CarryForward:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetMonth(ctx, "2026-07"); err == nil {
		t.Fatal("preview wrote a wallet month")
	}
	if len(preview.IncomeItems) == 0 || len(preview.Allocations) == 0 {
		t.Fatalf("preview rows = %#v", preview)
	}
	work := allocationByNameRaw(t, preview.Allocations, "Work Expense")
	work.Name = "Client Work"
	work.BudgetedCents = 42000
	work.DefaultCategories = []Category{{ID: "wallet-category-coffee"}}

	req := CreateMonthRequest{
		Month:               preview.Month.Month,
		OpeningBalanceCents: preview.Month.OpeningBalanceCents,
		WalletBalanceCents:  &preview.Month.WalletBalanceCents,
		IncomeItems:         incomePreviewRequests(preview.IncomeItems),
		Allocations:         allocationPreviewRequests(replacePreviewAllocation(preview.Allocations, work)),
	}
	if _, err := repo.CreateMonth(ctx, req); err != nil {
		t.Fatal(err)
	}
	summary, err := repo.Summary(ctx, "2026-07")
	if err != nil {
		t.Fatal(err)
	}
	clientWork := allocationByName(t, summary.Allocations, "Client Work")
	if clientWork.BudgetedCents != 42000 || clientWork.TemplateID == nil || *clientWork.TemplateID != workTemplate.ID {
		t.Fatalf("client work allocation = %#v", clientWork)
	}
	if len(clientWork.DefaultCategories) != 1 || clientWork.DefaultCategories[0].ID != "wallet-category-coffee" {
		t.Fatalf("client work defaults = %#v", clientWork.DefaultCategories)
	}
	if len(summary.IncomeItems) == 0 || summary.IncomeItems[0].ReceivedDate == nil || *summary.IncomeItems[0].ReceivedDate != "2026-07-25" {
		t.Fatalf("reviewed income rows = %#v", summary.IncomeItems)
	}
}

func TestCategorySettingsProtectUnsorted(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	category, err := repo.CreateCategory(ctx, CreateCategoryRequest{Name: "Snacks", SortOrder: 999})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := repo.UpdateCategory(ctx, category.ID, rawPatch(map[string]any{"name": "Office Snacks", "active": false}))
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "Office Snacks" || updated.Active {
		t.Fatalf("updated category = %#v", updated)
	}
	if err := repo.DeleteCategory(ctx, UnsortedCategoryID); err == nil {
		t.Fatal("expected unsorted delete error")
	}
	if _, err := repo.UpdateCategory(ctx, UnsortedCategoryID, rawPatch(map[string]any{"active": false})); err == nil {
		t.Fatal("expected unsorted deactivate error")
	}
}

func TestSettingsOrderFollowsSortOrderAcrossActiveStates(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	settings, err := repo.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	emergency := allocationTemplateByName(t, settings.AllocationTemplates, "Emergency Fund")
	if _, err := repo.UpdateAllocationTemplate(ctx, emergency.ID, rawPatch(map[string]any{
		"active":     false,
		"sort_order": -10,
	})); err != nil {
		t.Fatal(err)
	}
	freelance := incomeTemplateByName(t, settings.IncomeTemplates, "Freelance")
	if _, err := repo.UpdateIncomeTemplate(ctx, freelance.ID, rawPatch(map[string]any{
		"active":     false,
		"sort_order": -10,
	})); err != nil {
		t.Fatal(err)
	}
	foodID := categoryIDByName(t, settings.Categories, "Food")
	if _, err := repo.UpdateCategory(ctx, foodID, rawPatch(map[string]any{
		"active":     false,
		"sort_order": -10,
	})); err != nil {
		t.Fatal(err)
	}

	settings, err = repo.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if settings.AllocationTemplates[0].ID != emergency.ID {
		t.Fatalf("allocation order starts with %q, want %q", settings.AllocationTemplates[0].Name, emergency.Name)
	}
	if settings.IncomeTemplates[0].ID != freelance.ID {
		t.Fatalf("income order starts with %q, want %q", settings.IncomeTemplates[0].Name, freelance.Name)
	}
	if settings.Categories[0].ID != foodID {
		t.Fatalf("category order starts with %q, want Food", settings.Categories[0].Name)
	}
}

func TestReconciliationBalanceUpdateCreatesHiddenLedgerTransaction(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{
		Month:               "2026-05",
		OpeningBalanceCents: 100000,
		WalletBalanceCents:  int64Ptr(100000),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateIncome(ctx, "2026-05", CreateIncomeRequest{
		Name:           "Salary",
		AmountCents:    500000,
		AppliesToMonth: "2026-05",
	}); err != nil {
		t.Fatal(err)
	}
	work, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Work Expense", BudgetedCents: 50000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{
		AllocationID: work.ID,
		AmountCents:  1000,
		Date:         "2026-05-10",
		Rounded:      true,
	}); err != nil {
		t.Fatal(err)
	}

	result, err := repo.CreateBalanceUpdate(ctx, "2026-05", CreateBalanceUpdateRequest{
		NewBalanceCents:  599100,
		CreateAdjustment: true,
		AdjustmentReason: "rounding",
		AdjustmentNote:   stringPtr("rounded cash difference"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.BalanceUpdate.PreviousBalanceCents != 599000 || result.BalanceUpdate.ExpectedBalanceCents != 599000 {
		t.Fatalf("balance update = %#v", result.BalanceUpdate)
	}
	if result.Adjustment != nil {
		t.Fatalf("legacy adjustment = %#v", result.Adjustment)
	}
	if result.Transaction == nil || result.Transaction.Kind != "income" || result.Transaction.AmountCents != 100 ||
		result.Transaction.AllocationName != ReconciliationAllocationName || result.Transaction.CategoryName != ReconciliationCategoryName {
		t.Fatalf("reconciliation income transaction = %#v", result.Transaction)
	}
	summary, err := repo.Summary(ctx, "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	if summary.WalletBalanceCents != 599100 || summary.ExpectedBalanceCents != 599100 ||
		summary.IncomeTotalCents != 500100 || summary.SpendingTotalCents != 1000 ||
		summary.AdjustmentTotalCents != 0 || summary.VarianceCents != 0 {
		t.Fatalf("summary after reconciliation = %#v", summary)
	}
	if len(summary.Allocations) != 1 || summary.Allocations[0].Name != "Work Expense" {
		t.Fatalf("visible allocations = %#v", summary.Allocations)
	}
	if len(summary.BalanceUpdates) != 1 || len(summary.Adjustments) != 0 {
		t.Fatalf("reconciliation history = updates:%#v adjustments:%#v", summary.BalanceUpdates, summary.Adjustments)
	}
	settings, err := repo.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, category := range settings.Categories {
		if category.Name == ReconciliationCategoryName || category.SystemKey != nil && *category.SystemKey == ReconciliationCategorySystemKey {
			t.Fatalf("hidden adjustment category leaked into settings: %#v", settings.Categories)
		}
	}

	result, err = repo.CreateBalanceUpdate(ctx, "2026-05", CreateBalanceUpdateRequest{
		NewBalanceCents: 598900,
		Note:            stringPtr("cash count lower"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Transaction == nil || result.Transaction.Kind != "spend" || result.Transaction.AmountCents != 200 ||
		result.Transaction.AllocationName != ReconciliationAllocationName || result.Transaction.CategoryName != ReconciliationCategoryName {
		t.Fatalf("reconciliation expense transaction = %#v", result.Transaction)
	}
	summary = mustSummary(t, repo, ctx, "2026-05")
	if summary.WalletBalanceCents != 598900 || summary.ExpectedBalanceCents != 598900 ||
		summary.IncomeTotalCents != 500100 || summary.SpendingTotalCents != 1200 || summary.VarianceCents != 0 {
		t.Fatalf("summary after expense reconciliation = %#v", summary)
	}
}

func TestMonthBookAndDeleteMonthCascade(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	month, err := repo.CreateMonth(ctx, CreateMonthRequest{
		Month:               "2026-05",
		OpeningBalanceCents: 100000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateIncome(ctx, "2026-05", CreateIncomeRequest{
		Name:           "Salary",
		AmountCents:    500000,
		AppliesToMonth: "2026-05",
	}); err != nil {
		t.Fatal(err)
	}
	work, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{
		Name:               "Work Expense",
		BudgetedCents:      50000,
		DefaultCategoryIDs: []string{"wallet-category-office-supplies"},
	})
	if err != nil {
		t.Fatal(err)
	}
	food, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Food", BudgetedCents: 30000})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{
		AllocationID: work.ID,
		AmountCents:  5000,
		Date:         "2026-05-10",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SplitTransaction(ctx, parent.ID, CreateTransactionSplitRequest{Splits: []TransactionSplitInput{
		{AllocationID: work.ID, CategoryID: "wallet-category-office-supplies", AmountCents: 2000, Note: stringPtr("supplies")},
		{AllocationID: food.ID, CategoryID: "wallet-category-food", AmountCents: 3000, Note: stringPtr("meal")},
	}}); err != nil {
		t.Fatal(err)
	}
	update, err := repo.CreateBalanceUpdate(ctx, "2026-05", CreateBalanceUpdateRequest{NewBalanceCents: 595100})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateReconciliationAdjustment(ctx, "2026-05", CreateReconciliationAdjustmentRequest{
		AmountCents:     100,
		Reason:          "manual_correction",
		BalanceUpdateID: &update.BalanceUpdate.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CloseMonth(ctx, "2026-05"); err != nil {
		t.Fatal(err)
	}

	book, err := repo.ListMonthBook(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(book) != 1 {
		t.Fatalf("month book rows = %#v", book)
	}
	row := book[0]
	if row.Month != "2026-05" || row.Status != "closed" || row.AllocationCount != 2 || row.TransactionCount != 3 {
		t.Fatalf("month book row = %#v", row)
	}
	if row.IncomeTotalCents != 500100 || row.SpendingTotalCents != 5000 ||
		row.AdjustmentTotalCents != 100 || row.ExpectedBalanceCents != 595100 || row.VarianceCents != 0 {
		t.Fatalf("month book totals = %#v", row)
	}

	if err := repo.DeleteMonth(ctx, "2026-05"); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete closed month err = %v, want ErrConflict", err)
	}
	if _, err := repo.GetMonth(ctx, "2026-05"); err != nil {
		t.Fatalf("closed month should survive refused delete: %v", err)
	}
	if _, err := repo.ReopenMonth(ctx, "2026-05"); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteMonth(ctx, "2026-05"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetMonth(ctx, "2026-05"); err == nil {
		t.Fatal("expected deleted month to be missing")
	}
	assertCount(t, repo, "wallet_income_items", "month_id", month.ID, 0)
	assertCount(t, repo, "wallet_allocations", "month_id", month.ID, 0)
	assertCount(t, repo, "wallet_transactions", "month_id", month.ID, 0)
	assertCount(t, repo, "wallet_balance_updates", "month_id", month.ID, 0)
	assertCount(t, repo, "wallet_reconciliation_adjustments", "month_id", month.ID, 0)
	assertCount(t, repo, "wallet_allocation_default_categories", "allocation_id", work.ID, 0)
	assertCount(t, repo, "wallet_transaction_splits", "parent_transaction_id", parent.ID, 0)
}

func TestReviewReportsCloseAndSplitFlow(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{
		Month:               "2026-05",
		OpeningBalanceCents: 100000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateIncome(ctx, "2026-05", CreateIncomeRequest{
		Name:           "Salary",
		AmountCents:    500000,
		AppliesToMonth: "2026-05",
	}); err != nil {
		t.Fatal(err)
	}
	work, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Work Expense", BudgetedCents: 50000})
	if err != nil {
		t.Fatal(err)
	}
	food, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Food", BudgetedCents: 30000})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{
		AllocationID: work.ID,
		AmountCents:  5000,
		Date:         "2026-05-10",
		Note:         stringPtr("office day"),
	})
	if err != nil {
		t.Fatal(err)
	}

	review, err := repo.ReviewTransactions(ctx, "2026-05", ReviewFilters{CleanupOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(review.Transactions) != 1 || review.Transactions[0].ID != parent.ID {
		t.Fatalf("review transactions = %#v", review.Transactions)
	}
	detail, err := repo.AllocationDetail(ctx, work.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Allocation.SpentCents != 5000 || len(detail.CategoryBreakdown) != 1 || detail.CategoryBreakdown[0].CategoryName != "Unsorted" {
		t.Fatalf("allocation detail = %#v", detail)
	}

	lunchID := categoryIDByName(t, mustSummary(t, repo, ctx, "2026-05").Categories, "Lunch")
	grabID := categoryIDByName(t, mustSummary(t, repo, ctx, "2026-05").Categories, "Grab")
	split, err := repo.SplitTransaction(ctx, parent.ID, CreateTransactionSplitRequest{Splits: []TransactionSplitInput{
		{AllocationID: work.ID, CategoryID: lunchID, AmountCents: 2000, Note: stringPtr("lunch")},
		{AllocationID: food.ID, CategoryID: grabID, AmountCents: 3000, Note: stringPtr("grab")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(split.Children) != 2 {
		t.Fatalf("split = %#v", split)
	}
	summary, err := repo.Summary(ctx, "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	if summary.SpendingTotalCents != 5000 || summary.ExpectedBalanceCents != 595000 || summary.VarianceCents != 0 {
		t.Fatalf("summary after split = %#v", summary)
	}
	workDetail, err := repo.AllocationDetail(ctx, work.ID)
	if err != nil {
		t.Fatal(err)
	}
	if workDetail.Allocation.SpentCents != 2000 {
		t.Fatalf("work spent after split = %#v", workDetail.Allocation)
	}
	categoryReport, err := repo.CategoryReport(ctx, "2026-05", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(categoryReport) != 2 {
		t.Fatalf("category report = %#v", categoryReport)
	}
	allocationReport, err := repo.AllocationReport(ctx, "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	if len(allocationReport) != 2 {
		t.Fatalf("allocation report = %#v", allocationReport)
	}
	monthlyReport, err := repo.MonthlyReport(ctx, "2026-05", "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	if len(monthlyReport) != 1 || monthlyReport[0].SpendingTotalCents != 5000 {
		t.Fatalf("monthly report = %#v", monthlyReport)
	}
	if err := repo.DeleteTransaction(ctx, split.Children[0].ID); err == nil {
		t.Fatal("expected split child delete to fail")
	}
	if err := repo.DeleteTransaction(ctx, parent.ID); err != nil {
		t.Fatal(err)
	}
	summary, err = repo.Summary(ctx, "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	if summary.SpendingTotalCents != 0 {
		t.Fatalf("summary after split parent delete = %#v", summary)
	}
	closed, err := repo.CloseMonth(ctx, "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	if closed.Status != "closed" || closed.ClosedWalletBalanceCents == nil || *closed.ClosedWalletBalanceCents != 600000 {
		t.Fatalf("closed month = %#v", closed)
	}
	if _, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{AllocationID: work.ID, AmountCents: 100, Date: "2026-05-11"}); err == nil {
		t.Fatal("expected closed month mutation to fail")
	}
	if _, err := repo.UpdateAllocation(ctx, work.ID, rawPatch(map[string]any{"budgeted_cents": 75000})); err == nil {
		t.Fatal("expected closed month allocation edit to fail")
	}
	reopened, err := repo.ReopenMonth(ctx, "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Status != "open" || reopened.ClosedAt != nil {
		t.Fatalf("reopened month = %#v", reopened)
	}
}

func TestAllocationDetailEditsUpdateSummary(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-08"}); err != nil {
		t.Fatal(err)
	}
	allocation, err := repo.CreateAllocation(ctx, "2026-08", CreateAllocationRequest{
		Name:               "Work Expense",
		BudgetedCents:      10000,
		Type:               "flexible",
		DefaultCategoryIDs: []string{"wallet-category-office-supplies"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateTransaction(ctx, "2026-08", CreateTransactionRequest{
		AllocationID: allocation.ID,
		CategoryID:   "wallet-category-office-supplies",
		Date:         "2026-08-01",
		AmountCents:  2500,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateAllocation(ctx, allocation.ID, rawPatch(map[string]any{
		"name":           "Client Work",
		"budgeted_cents": 15000,
		"type":           "fixed",
		"carry_forward":  true,
		"active":         true,
	})); err != nil {
		t.Fatal(err)
	}
	detail, err := repo.AllocationDetail(ctx, allocation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Allocation.Name != "Client Work" || detail.Allocation.BudgetedCents != 15000 || detail.Allocation.RemainingCents != 12500 || detail.Allocation.Type != "fixed" || !detail.Allocation.CarryForward {
		t.Fatalf("allocation detail after edit = %#v", detail.Allocation)
	}
	if len(detail.Allocation.DefaultCategories) != 1 || detail.Allocation.DefaultCategories[0].ID != "wallet-category-office-supplies" {
		t.Fatalf("allocation defaults = %#v", detail.Allocation.DefaultCategories)
	}
}

func TestDeleteAllocationRefusesWhenTransactionsReferenceIt(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{
		Month: "2026-05",
		IncomeItems: []MonthPreviewIncomeItemRequest{{
			Name: "Salary", AmountCents: 500000, AppliesToMonth: "2026-05",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	work, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Work", BudgetedCents: 50000})
	if err != nil {
		t.Fatal(err)
	}
	food, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Food", BudgetedCents: 30000})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Empty", BudgetedCents: 1000})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{AllocationID: work.ID, AmountCents: 5000, Date: "2026-05-10"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SplitTransaction(ctx, parent.ID, CreateTransactionSplitRequest{Splits: []TransactionSplitInput{
		{AllocationID: work.ID, AmountCents: 2000},
		{AllocationID: food.ID, AmountCents: 3000},
	}}); err != nil {
		t.Fatal(err)
	}
	before := mustSummary(t, repo, ctx, "2026-05")

	for _, allocation := range []Allocation{work, food} {
		err := repo.DeleteAllocation(ctx, allocation.ID)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("delete %s allocation err = %v, want ErrConflict", allocation.Name, err)
		}
	}
	assertCount(t, repo, "wallet_transactions", "parent_transaction_id", parent.ID, 2)
	after := mustSummary(t, repo, ctx, "2026-05")
	if after.WalletBalanceCents != before.WalletBalanceCents || after.VarianceCents != 0 || after.SpendingTotalCents != 5000 {
		t.Fatalf("summary changed by refused delete: before=%#v after=%#v", before, after)
	}

	if err := repo.DeleteAllocation(ctx, empty.ID); err != nil {
		t.Fatalf("delete empty allocation: %v", err)
	}
	if err := repo.DeleteTransaction(ctx, parent.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteAllocation(ctx, food.ID); err != nil {
		t.Fatalf("delete food allocation after removing transactions: %v", err)
	}
	if summary := mustSummary(t, repo, ctx, "2026-05"); summary.VarianceCents != 0 || summary.WalletBalanceCents != 500000 {
		t.Fatalf("summary after cleanup = %#v", summary)
	}
}

func TestCarryForwardIgnoresSplitParentOnceSplit(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	settings, err := repo.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	emergency := allocationTemplateByName(t, settings.AllocationTemplates, "Emergency Fund")
	if _, err := repo.UpdateAllocationTemplate(ctx, emergency.ID, rawPatch(map[string]any{
		"default_amount_cents": 10000,
		"carry_forward":        true,
		"active":               true,
	})); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-05", UseTemplates: true, CarryForward: true}); err != nil {
		t.Fatal(err)
	}
	may := mustSummary(t, repo, ctx, "2026-05")
	emergencyAllocation := allocationByName(t, may.Allocations, "Emergency Fund")

	juneRequest := CreateMonthRequest{Month: "2026-06", UseTemplates: true, CarryForward: true}
	preview, err := repo.PreviewMonth(ctx, juneRequest)
	if err != nil {
		t.Fatal(err)
	}
	if got := allocationByNameRaw(t, preview.Allocations, "Emergency Fund").BudgetedCents; got != 20000 {
		t.Fatalf("june emergency preview without transactions = %d, want 20000", got)
	}

	misc, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Misc", BudgetedCents: 5000})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{
		AllocationID: emergencyAllocation.ID,
		Date:         "2026-05-15",
		AmountCents:  2500,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SplitTransaction(ctx, parent.ID, CreateTransactionSplitRequest{Splits: []TransactionSplitInput{
		{AllocationID: emergencyAllocation.ID, AmountCents: 1000},
		{AllocationID: misc.ID, AmountCents: 1500},
	}}); err != nil {
		t.Fatal(err)
	}

	preview, err = repo.PreviewMonth(ctx, juneRequest)
	if err != nil {
		t.Fatal(err)
	}
	if got := allocationByNameRaw(t, preview.Allocations, "Emergency Fund").BudgetedCents; got != 19000 {
		t.Fatalf("june emergency preview after split = %d, want 19000 (10000 default + 9000 remaining)", got)
	}
}

func TestBalanceUpdateClearsVarianceAndRecordsAppliedDifference(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-05", OpeningBalanceCents: 0}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateIncome(ctx, "2026-05", CreateIncomeRequest{Name: "Salary", AmountCents: 500000, AppliesToMonth: "2026-05"}); err != nil {
		t.Fatal(err)
	}
	month, err := repo.UpdateMonth(ctx, "2026-05", rawPatch(map[string]any{"opening_balance_cents": 10000}))
	if err != nil {
		t.Fatal(err)
	}
	// Opening is part of the derived wallet balance, so editing it shifts the
	// wallet by the same delta and keeps variance unchanged.
	if month.OpeningBalanceCents != 10000 || month.WalletBalanceCents != 510000 {
		t.Fatalf("month after opening edit = %#v", month)
	}
	if summary := mustSummary(t, repo, ctx, "2026-05"); summary.ExpectedBalanceCents != 510000 || summary.VarianceCents != 0 {
		t.Fatalf("summary after opening edit = %#v", summary)
	}

	assertBalanceUpdateClearsVariance := func(newBalance int64) {
		t.Helper()
		result, err := repo.CreateBalanceUpdate(ctx, "2026-05", CreateBalanceUpdateRequest{NewBalanceCents: newBalance})
		if err != nil {
			t.Fatal(err)
		}
		update := result.BalanceUpdate
		if update.DifferenceCents != newBalance-update.ExpectedBalanceCents {
			t.Fatalf("balance update difference = %#v", update)
		}
		var applied int64
		if result.Transaction != nil {
			applied = result.Transaction.AmountCents
			if result.Transaction.Kind == "spend" {
				applied = -applied
			}
		}
		if applied != update.DifferenceCents {
			t.Fatalf("ledger adjustment %d != recorded difference %d (transaction=%#v)", applied, update.DifferenceCents, result.Transaction)
		}
		summary := mustSummary(t, repo, ctx, "2026-05")
		if summary.WalletBalanceCents != newBalance || summary.ExpectedBalanceCents != newBalance || summary.VarianceCents != 0 {
			t.Fatalf("summary after balance update to %d = %#v", newBalance, summary)
		}
	}
	assertBalanceUpdateClearsVariance(505000)

	// A manual wallet override leaves variance; the next balance update must
	// clear it rather than carry it forward.
	if _, err := repo.UpdateMonth(ctx, "2026-05", rawPatch(map[string]any{"wallet_balance_cents": 495000})); err != nil {
		t.Fatal(err)
	}
	if summary := mustSummary(t, repo, ctx, "2026-05"); summary.VarianceCents != -10000 {
		t.Fatalf("variance after manual override = %#v", summary)
	}
	assertBalanceUpdateClearsVariance(500000)
}

func TestSplitParentAmountCannotBeEdited(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-05", OpeningBalanceCents: 100000}); err != nil {
		t.Fatal(err)
	}
	work, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Work", BudgetedCents: 50000})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{AllocationID: work.ID, AmountCents: 5000, Date: "2026-05-10"})
	if err != nil {
		t.Fatal(err)
	}
	split, err := repo.SplitTransaction(ctx, parent.ID, CreateTransactionSplitRequest{Splits: []TransactionSplitInput{
		{AmountCents: 2000},
		{AmountCents: 3000},
	}})
	if err != nil {
		t.Fatal(err)
	}
	before := mustSummary(t, repo, ctx, "2026-05")

	if _, err := repo.UpdateTransaction(ctx, parent.ID, rawPatch(map[string]any{"amount_cents": 9000})); !errors.Is(err, ErrValidation) {
		t.Fatalf("split parent amount edit err = %v, want validation error", err)
	}
	if _, err := repo.UpdateTransaction(ctx, split.Children[0].ID, rawPatch(map[string]any{"amount_cents": 2500})); !errors.Is(err, ErrValidation) {
		t.Fatalf("split child amount edit err = %v, want validation error", err)
	}
	if updated, err := repo.UpdateTransaction(ctx, parent.ID, rawPatch(map[string]any{"note": "still editable"})); err != nil || updated.AmountCents != 5000 {
		t.Fatalf("split parent note edit = %#v, %v", updated, err)
	}
	after := mustSummary(t, repo, ctx, "2026-05")
	if after.WalletBalanceCents != before.WalletBalanceCents || after.SpendingTotalCents != 5000 || after.VarianceCents != 0 {
		t.Fatalf("summary changed: before=%#v after=%#v", before, after)
	}
}

func TestTransactionDatesMustFallInsideTheirMonth(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-05", OpeningBalanceCents: 100000}); err != nil {
		t.Fatal(err)
	}
	work, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Work", BudgetedCents: 50000})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{AllocationID: work.ID, AmountCents: 100, Date: "2026-06-01"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("create with out-of-month date err = %v, want validation error", err)
	}
	defaulted, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{AllocationID: work.ID, AmountCents: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if want := defaultDateForMonth("2026-05"); defaulted.Date != want || !strings.HasPrefix(defaulted.Date, "2026-05-") {
		t.Fatalf("defaulted date = %q, want %q", defaulted.Date, want)
	}
	if _, err := repo.UpdateTransaction(ctx, defaulted.ID, rawPatch(map[string]any{"date": "2026-04-30"})); !errors.Is(err, ErrValidation) {
		t.Fatalf("update with out-of-month date err = %v, want validation error", err)
	}
	if updated, err := repo.UpdateTransaction(ctx, defaulted.ID, rawPatch(map[string]any{"date": "2026-05-20"})); err != nil || updated.Date != "2026-05-20" {
		t.Fatalf("update with in-month date = %#v, %v", updated, err)
	}
	if _, err := repo.SplitTransaction(ctx, defaulted.ID, CreateTransactionSplitRequest{Splits: []TransactionSplitInput{
		{AmountCents: 400, Date: "2026-05-21"},
		{AmountCents: 600, Date: "2026-07-01"},
	}}); !errors.Is(err, ErrValidation) {
		t.Fatalf("split with out-of-month date err = %v, want validation error", err)
	}
	split, err := repo.SplitTransaction(ctx, defaulted.ID, CreateTransactionSplitRequest{Splits: []TransactionSplitInput{
		{AmountCents: 400, Date: "2026-05-21"},
		{AmountCents: 600},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if split.Children[0].Date != "2026-05-20" && split.Children[1].Date != "2026-05-20" {
		t.Fatalf("split child without date should inherit parent date: %#v", split.Children)
	}

	// Today's month defaults to today's local date.
	today := time.Now()
	currentKey := today.Format("2006-01")
	if currentKey != "2026-05" {
		if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: currentKey}); err != nil {
			t.Fatal(err)
		}
	}
	current, err := repo.CreateAllocation(ctx, currentKey, CreateAllocationRequest{Name: "Now", BudgetedCents: 1000})
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := repo.CreateTransaction(ctx, currentKey, CreateTransactionRequest{AllocationID: current.ID, AmountCents: 100})
	if err != nil {
		t.Fatal(err)
	}
	if transaction.Date != today.Format("2006-01-02") {
		t.Fatalf("current month default date = %q, want today %q", transaction.Date, today.Format("2006-01-02"))
	}
}

func TestPatchRejectsNullForNonNullableFields(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-05", OpeningBalanceCents: 100000}); err != nil {
		t.Fatal(err)
	}
	work, err := repo.CreateAllocation(ctx, "2026-05", CreateAllocationRequest{Name: "Work", BudgetedCents: 50000, CarryForward: true})
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := repo.CreateTransaction(ctx, "2026-05", CreateTransactionRequest{AllocationID: work.ID, AmountCents: 1000, Date: "2026-05-10", Rounded: true})
	if err != nil {
		t.Fatal(err)
	}
	nullPatch := func(field string) map[string]json.RawMessage {
		return map[string]json.RawMessage{field: json.RawMessage("null")}
	}
	expectNullRejected := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrValidation) || !strings.Contains(err.Error(), "cannot be null") {
			t.Fatalf("%s: err = %v, want \"cannot be null\" validation error", name, err)
		}
	}
	_, err = repo.UpdateMonth(ctx, "2026-05", nullPatch("opening_balance_cents"))
	expectNullRejected("month opening", err)
	_, err = repo.UpdateMonth(ctx, "2026-05", nullPatch("wallet_balance_cents"))
	expectNullRejected("month wallet", err)
	_, err = repo.UpdateAllocation(ctx, work.ID, nullPatch("budgeted_cents"))
	expectNullRejected("allocation budget", err)
	_, err = repo.UpdateAllocation(ctx, work.ID, nullPatch("carry_forward"))
	expectNullRejected("allocation carry_forward", err)
	_, err = repo.UpdateAllocation(ctx, work.ID, nullPatch("sort_order"))
	expectNullRejected("allocation sort_order", err)
	_, err = repo.UpdateTransaction(ctx, transaction.ID, nullPatch("amount_cents"))
	expectNullRejected("transaction amount", err)
	_, err = repo.UpdateTransaction(ctx, transaction.ID, nullPatch("rounded"))
	expectNullRejected("transaction rounded", err)

	summary := mustSummary(t, repo, ctx, "2026-05")
	if summary.Month.OpeningBalanceCents != 100000 || summary.WalletBalanceCents != 99000 || summary.VarianceCents != 0 {
		t.Fatalf("summary changed by rejected null patches = %#v", summary)
	}

	// Genuinely nullable fields still accept null.
	updated, err := repo.UpdateTransaction(ctx, transaction.ID, nullPatch("note"))
	if err != nil || updated.Note != nil {
		t.Fatalf("null note = %#v, %v", updated, err)
	}
	settings, err := repo.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	salary := incomeTemplateByName(t, settings.IncomeTemplates, "Salary")
	template, err := repo.UpdateIncomeTemplate(ctx, salary.ID, nullPatch("default_day"))
	if err != nil || template.DefaultDay != nil {
		t.Fatalf("null default_day = %#v, %v", template, err)
	}
}

func TestReconciliationCategoryNeverClaimsUserAdjustmentCategory(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()

	// Simulate a database without the system category where the user owns a
	// category called "Adjustment".
	if _, err := repo.db.ExecContext(ctx, `DELETE FROM wallet_categories WHERE system_key = ?`, ReconciliationCategorySystemKey); err != nil {
		t.Fatal(err)
	}
	userCategory, err := repo.CreateCategory(ctx, CreateCategoryRequest{Name: ReconciliationCategoryName})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-05", OpeningBalanceCents: 100000}); err != nil {
		t.Fatal(err)
	}
	result, err := repo.CreateBalanceUpdate(ctx, "2026-05", CreateBalanceUpdateRequest{NewBalanceCents: 100500})
	if err != nil {
		t.Fatal(err)
	}
	if result.Transaction == nil || result.Transaction.CategoryID == userCategory.ID || result.Transaction.CategoryName != "Adjustment (system)" {
		t.Fatalf("reconciliation transaction = %#v", result.Transaction)
	}
	stillUser, err := repo.GetCategory(ctx, userCategory.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stillUser.SystemKey != nil || stillUser.Name != ReconciliationCategoryName {
		t.Fatalf("user category was claimed: %#v", stillUser)
	}
	if _, err := repo.UpdateCategory(ctx, userCategory.ID, rawPatch(map[string]any{"sort_order": 5})); err != nil {
		t.Fatalf("user Adjustment category should stay editable: %v", err)
	}
	// A second reconciliation reuses the system category.
	again, err := repo.CreateBalanceUpdate(ctx, "2026-05", CreateBalanceUpdateRequest{NewBalanceCents: 100000})
	if err != nil {
		t.Fatal(err)
	}
	if again.Transaction == nil || again.Transaction.CategoryID != result.Transaction.CategoryID {
		t.Fatalf("second reconciliation transaction = %#v", again.Transaction)
	}
}

func TestMigration007KeepsUserAdjustmentCategory(t *testing.T) {
	ctx := context.Background()
	migrationsDir := t.TempDir()
	files, err := filepath.Glob(filepath.Join("..", "..", "migrations", "*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	var migration007 string
	for _, file := range files {
		if strings.HasPrefix(filepath.Base(file), "007_") {
			migration007 = file
			continue
		}
		if filepath.Base(file) > "007" {
			continue
		}
		copyFile(t, file, filepath.Join(migrationsDir, filepath.Base(file)))
	}
	if migration007 == "" {
		t.Fatal("migration 007 not found")
	}
	dbPath := filepath.Join(t.TempDir(), "wallet.db")
	open := func() *db.DB {
		database, err := db.Open(ctx, db.Config{Path: dbPath, MigrationsDir: migrationsDir, AppEnv: "test"})
		if err != nil {
			t.Fatal(err)
		}
		return database
	}
	database := open()
	if _, err := database.ExecContext(ctx, `INSERT INTO wallet_categories (id, name, active, sort_order, created_at, updated_at)
		VALUES ('user-adjustment', 'Adjustment', 1, 7, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	_ = database.Close()

	copyFile(t, migration007, filepath.Join(migrationsDir, filepath.Base(migration007)))
	database = open()
	defer database.Close()
	var userKey sql.NullString
	var userSort int
	if err := database.QueryRowContext(ctx, `SELECT system_key, sort_order FROM wallet_categories WHERE id = 'user-adjustment'`).Scan(&userKey, &userSort); err != nil {
		t.Fatal(err)
	}
	if userKey.Valid || userSort != 7 {
		t.Fatalf("user Adjustment category modified by migration: key=%v sort=%d", userKey, userSort)
	}
	var systemID, systemName string
	if err := database.QueryRowContext(ctx, `SELECT id, name FROM wallet_categories WHERE system_key = ?`, ReconciliationCategorySystemKey).Scan(&systemID, &systemName); err != nil {
		t.Fatal(err)
	}
	if systemID != ReconciliationCategoryID || systemName != "Adjustment (system)" {
		t.Fatalf("system category = %s %q", systemID, systemName)
	}
}

func copyFile(t *testing.T, from string, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWriteErrorMapsStatusCodes(t *testing.T) {
	repo, cleanup := newTestRepository(t)
	defer cleanup()
	ctx := context.Background()
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)

	if _, err := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-05"}); err != nil {
		t.Fatal(err)
	}
	_, duplicateMonthErr := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-05"})
	_, invalidMonthErr := repo.CreateMonth(ctx, CreateMonthRequest{Month: "2026-13"})
	_, missingMonthErr := repo.GetMonth(ctx, "2026-01")
	_, invalidPatchErr := repo.UpdateMonth(ctx, "2026-05", map[string]json.RawMessage{"opening_balance_cents": json.RawMessage(`"abc"`)})
	if _, err := repo.CreateCategory(ctx, CreateCategoryRequest{Name: "Snacks"}); err != nil {
		t.Fatal(err)
	}
	_, duplicateCategoryErr := repo.CreateCategory(ctx, CreateCategoryRequest{Name: "Snacks"})
	if _, err := repo.CloseMonth(ctx, "2026-05"); err != nil {
		t.Fatal(err)
	}
	_, closedMonthErr := repo.CreateIncome(ctx, "2026-05", CreateIncomeRequest{Name: "Salary", AmountCents: 100})

	cases := []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{"validation", invalidMonthErr, http.StatusBadRequest, "month must use YYYY-MM"},
		{"patch type", invalidPatchErr, http.StatusBadRequest, "opening_balance_cents must be an integer"},
		{"not found", missingMonthErr, http.StatusNotFound, ""},
		{"duplicate month", duplicateMonthErr, http.StatusConflict, "wallet month already exists"},
		{"closed month", closedMonthErr, http.StatusConflict, "wallet month is closed"},
		{"unique constraint", duplicateCategoryErr, http.StatusConflict, "A wallet record with the same value already exists"},
		{"foreign key", fmt.Errorf("delete wallet_categories: %w", errors.New("FOREIGN KEY constraint failed (787)")), http.StatusConflict, "This record is still in use by other wallet data"},
		{"internal", fmt.Errorf("list wallet months: %w", errors.New("disk I/O error")), http.StatusInternalServerError, "Internal error"},
	}
	for _, tc := range cases {
		if tc.err == nil {
			t.Fatalf("%s: expected an error", tc.name)
		}
		rec := httptest.NewRecorder()
		writeError(rec, httptest.NewRequest(http.MethodGet, "/api/wallet/months", nil), tc.err)
		if rec.Code != tc.status {
			t.Fatalf("%s: status = %d, want %d (body=%s)", tc.name, rec.Code, tc.status, rec.Body.String())
		}
		if tc.message != "" && !strings.Contains(rec.Body.String(), tc.message) {
			t.Fatalf("%s: body = %s, want message %q", tc.name, rec.Body.String(), tc.message)
		}
	}
}

func newTestRepository(t *testing.T) (*Repository, func()) {
	t.Helper()
	database, err := db.Open(context.Background(), db.Config{
		Path:          filepath.Join(t.TempDir(), "wallet.db"),
		MigrationsDir: filepath.Join("..", "..", "migrations"),
		AppEnv:        "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return NewRepository(database), func() { _ = database.Close() }
}

func categoryIDByName(t *testing.T, categories []Category, name string) string {
	t.Helper()
	for _, category := range categories {
		if category.Name == name {
			return category.ID
		}
	}
	t.Fatalf("category %q not found in %#v", name, categories)
	return ""
}

func stringPtr(value string) *string {
	return &value
}

func int64Ptr(value int64) *int64 {
	return &value
}

func assertCount(t *testing.T, repo *Repository, table string, column string, value string, want int) {
	t.Helper()
	var got int
	query := "SELECT COUNT(*) FROM " + table + " WHERE " + column + " = ?"
	if err := repo.db.QueryRowContext(context.Background(), query, value).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s count for %s = %d, want %d", table, value, got, want)
	}
}

func rawPatch(value map[string]any) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(value))
	for key, item := range value {
		raw, _ := json.Marshal(item)
		out[key] = raw
	}
	return out
}

func allocationTemplateByName(t *testing.T, templates []AllocationTemplate, name string) AllocationTemplate {
	t.Helper()
	for _, template := range templates {
		if template.Name == name {
			return template
		}
	}
	t.Fatalf("allocation template %q not found in %#v", name, templates)
	return AllocationTemplate{}
}

func incomeTemplateByName(t *testing.T, templates []IncomeTemplate, name string) IncomeTemplate {
	t.Helper()
	for _, template := range templates {
		if template.Name == name {
			return template
		}
	}
	t.Fatalf("income template %q not found in %#v", name, templates)
	return IncomeTemplate{}
}

func allocationByName(t *testing.T, allocations []AllocationSummary, name string) AllocationSummary {
	t.Helper()
	for _, allocation := range allocations {
		if allocation.Name == name {
			return allocation
		}
	}
	t.Fatalf("allocation %q not found in %#v", name, allocations)
	return AllocationSummary{}
}

func allocationByNameRaw(t *testing.T, allocations []Allocation, name string) Allocation {
	t.Helper()
	for _, allocation := range allocations {
		if allocation.Name == name {
			return allocation
		}
	}
	t.Fatalf("allocation %q not found in %#v", name, allocations)
	return Allocation{}
}

func replacePreviewAllocation(allocations []Allocation, replacement Allocation) []Allocation {
	out := append([]Allocation{}, allocations...)
	for i := range out {
		if out[i].ID == replacement.ID {
			out[i] = replacement
			return out
		}
	}
	return append(out, replacement)
}

func incomePreviewRequests(items []IncomeItem) []MonthPreviewIncomeItemRequest {
	out := make([]MonthPreviewIncomeItemRequest, 0, len(items))
	for _, item := range items {
		out = append(out, MonthPreviewIncomeItemRequest{
			Name:           item.Name,
			AmountCents:    item.AmountCents,
			ReceivedDate:   item.ReceivedDate,
			AppliesToMonth: item.AppliesToMonth,
			Notes:          item.Notes,
		})
	}
	return out
}

func allocationPreviewRequests(allocations []Allocation) []MonthPreviewAllocationRequest {
	out := make([]MonthPreviewAllocationRequest, 0, len(allocations))
	for _, allocation := range allocations {
		active := allocation.Active
		out = append(out, MonthPreviewAllocationRequest{
			TemplateID:         allocation.TemplateID,
			Name:               allocation.Name,
			BudgetedCents:      allocation.BudgetedCents,
			Type:               allocation.Type,
			CarryForward:       allocation.CarryForward,
			SortOrder:          allocation.SortOrder,
			Active:             &active,
			DefaultCategoryIDs: categoryIDs(allocation.DefaultCategories),
		})
	}
	return out
}

func mustSummary(t *testing.T, repo *Repository, ctx context.Context, month string) MonthSummary {
	t.Helper()
	summary, err := repo.Summary(ctx, month)
	if err != nil {
		t.Fatal(err)
	}
	return summary
}
