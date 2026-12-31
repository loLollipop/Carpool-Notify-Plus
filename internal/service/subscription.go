package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"
	"unicode"

	"carpool-notify/internal/config"
	"carpool-notify/internal/cycle"
	"carpool-notify/internal/db"
	"carpool-notify/internal/model"
	"carpool-notify/internal/notify"
)

const (
	maxAttempts = 5

	maxRedeemAnnouncementTitleLength   = 80
	maxRedeemAnnouncementIntroLength   = 300
	maxRedeemAnnouncementItemLength    = 300
	maxRedeemAnnouncementItemCount     = 6
	maxRedeemSupportTitleLength        = 60
	maxRedeemSupportDescriptionLength  = 160
	maxRedeemSupportContactLabelLength = 30
	maxRedeemSupportWechatIDLength     = 80
	maxRedeemQRCodeDataURLLength       = 1500000
	maxRedeemBenefitLabelLength        = 80
	maxRedeemBenefitValueLength        = 80
	maxRedeemWeeklyQuotaUSD            = 100000
	maxRedeemPromotionBadgeLength      = 8
	maxRedeemPromotionTextLength       = 120
	maxRedeemPromotionURLLength        = 2048
	maxRedeemPromotionCTALabelLength   = 12
)

// SubscriptionService handles subscription CRUD and presentation helpers.
type SubscriptionService struct {
	Store          *db.Store
	Config         config.Config
	Notify         notify.Registry
	Clock          func() time.Time
	MarketClient   MarketHTTPDoer
	MarketPriceURL string

	runtimeConfigMu sync.RWMutex
	marketRefreshMu sync.Mutex
	marketCache     marketCacheState
	// dueNotificationMu orders extension revisions and payment cancellations with
	// notification delivery. Database CAS guards stale due-notification workers.
	dueNotificationMu sync.Mutex
}

// NewNotifyRegistry builds senders from runtime configuration.
func NewNotifyRegistry(configuration config.Config) notify.Registry {
	registry := notify.Registry{}
	if configuration.GotifyConfigured() {
		registry.Gotify = notify.GotifySender{
			BaseURL: configuration.GotifyURL,
			Token:   configuration.GotifyToken,
		}
	}
	if configuration.IYUUConfigured() {
		registry.IYUU = notify.IYUUSender{Token: configuration.IYUUToken}
	}
	if configuration.SMTPConfigured() {
		registry.SMTP = notify.SMTPSender{
			Host:     configuration.SMTPHost,
			Port:     configuration.SMTPPort,
			Username: configuration.SMTPUsername,
			Password: configuration.SMTPPassword,
			From:     configuration.SMTPFrom,
			To:       notify.ParseSMTPRecipients(configuration.SMTPTo),
		}
	}
	return registry
}

// ApplyConfig refreshes runtime notification senders after config.toml changes.
func (service *SubscriptionService) ApplyConfig(configuration config.Config) {
	registry := NewNotifyRegistry(configuration)
	service.runtimeConfigMu.Lock()
	defer service.runtimeConfigMu.Unlock()
	service.Config = configuration
	service.Notify = registry
}

// runtimeConfigSnapshot returns one consistent configuration/sender pair.
// Settings can be updated while the scheduler is running, so callers must not
// read Config and Notify independently.
func (service *SubscriptionService) runtimeConfigSnapshot() (config.Config, notify.Registry) {
	service.runtimeConfigMu.RLock()
	defer service.runtimeConfigMu.RUnlock()
	return service.Config, service.Notify
}

func (service *SubscriptionService) now() time.Time {
	if service.Clock != nil {
		return service.Clock().In(cycle.Location)
	}
	return cycle.Now()
}

// SubscriptionView is a list/card presentation model.
type SubscriptionView struct {
	AccountPaused              bool               `json:"account_paused"`
	RenewalDeferred            bool               `json:"renewal_deferred"`
	DeferredAtLabel            string             `json:"deferred_at_label"`
	Subscription               model.Subscription `json:"subscription"`
	PriceYuan                  string             `json:"price_yuan"`
	NextPriceYuan              string             `json:"next_price_yuan"`
	NextPriceEffectiveDueDate  string             `json:"next_price_effective_due_date"`
	CostYuan                   string             `json:"cost_yuan"`
	AllocatedCostYuan          string             `json:"allocated_cost_yuan"`
	AgencyFeeYuan              string             `json:"agency_fee_yuan"`
	ProfitYuan                 string             `json:"profit_yuan"`
	AllocatedProfitYuan        string             `json:"allocated_profit_yuan"`
	CycleDesc                  string             `json:"cycle_desc"`
	NextDueDate                string             `json:"next_due_date"`
	DaysRemaining              int                `json:"days_remaining"`
	CycleDays                  int                `json:"cycle_days"`
	CurrentPeriodStartDate     string             `json:"current_period_start_date"`
	CurrentPeriodEndDate       string             `json:"current_period_end_date"`
	CurrentPeriodPaid          bool               `json:"current_period_paid"`
	ChannelLabels              []string           `json:"channel_labels"`
	OffsetsText                string             `json:"offsets_text"`
	LastError                  string             `json:"last_error"`
	AccountID                  int64              `json:"account_id"`
	AccountSerial              int64              `json:"account_serial"`
	AccountDisplayEmail        string             `json:"account_display_email"`
	AccountSpaceRole           AccountSpaceRole   `json:"account_space_role"`
	AccountName                string             `json:"account_name"`
	SeatID                     int64              `json:"seat_id"`
	SeatName                   string             `json:"seat_name"`
	BoardedAt                  string             `json:"boarded_at"`
	ArchivedAtLabel            string             `json:"archived_at_label"`
	SeatFrozenUntilLabel       string             `json:"seat_frozen_until_label"`
	CancellationPending        bool               `json:"cancellation_pending"`
	CancellationCaseID         int64              `json:"cancellation_case_id"`
	CancellationExpiresAtLabel string             `json:"cancellation_expires_at_label"`
	// BillCount is set for archived rows (used to gate soft-delete).
	BillCount int `json:"bill_count"`
	// CanSoftDelete mirrors every server-side deletion guard used by archived rows.
	CanSoftDelete bool `json:"can_soft_delete"`
}

// ListView returns subscriptions with computed display fields.
func (service *SubscriptionService) ListView() ([]SubscriptionView, error) {
	if _, err := service.Store.RestoreExpiredCancellationRequests(service.now()); err != nil {
		return nil, err
	}
	subscriptions, err := service.Store.ListSubscriptions()
	if err != nil {
		return nil, err
	}
	errorsBySubscription, err := service.Store.LatestErrorsBySubscription()
	if err != nil {
		return nil, err
	}
	bills, err := service.Store.ListBills()
	if err != nil {
		return nil, err
	}
	paidDueDates := paidDueDatesBySubscription(bills)
	multiPeriodRenewalEnds, err := service.Store.ListApprovedMultiPeriodRenewalEndDates(
		subscriptionIDsForProgress(subscriptions),
	)
	if err != nil {
		return nil, err
	}

	now := service.now()
	views := make([]SubscriptionView, 0, len(subscriptions))
	for _, subscription := range subscriptions {
		view, err := service.buildViewWithPaidDueDates(
			subscription,
			now,
			errorsBySubscription[subscription.ID],
			paidDueDates[subscription.ID],
			multiPeriodRenewalEnds[subscription.ID],
		)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	if err := service.allocateActiveAccountCosts(views); err != nil {
		return nil, err
	}
	return views, nil
}

// paidDueDatesBySubscription groups the ledger in one pass so list pages do
// not issue one SQL query per subscription. Dates are sorted because the
// unpaid-period detector treats the first entry as the trustworthy ledger
// boundary.
func paidDueDatesBySubscription(bills []model.Bill) map[int64][]string {
	grouped := make(map[int64][]string)
	for _, bill := range bills {
		grouped[bill.SubscriptionID] = append(grouped[bill.SubscriptionID], bill.DueDate)
	}
	for subscriptionID := range grouped {
		sort.Strings(grouped[subscriptionID])
	}
	return grouped
}

func subscriptionIDsForProgress(subscriptions []model.Subscription) []int64 {
	result := make([]int64, 0, len(subscriptions))
	for _, subscription := range subscriptions {
		result = append(result, subscription.ID)
	}
	return result
}

// allocateActiveAccountCosts spreads each owner account's monthly cost across
// its active non-resale customers. The allocated cents always add back up to
// exactly one account cost, including costs that do not divide evenly.
func (service *SubscriptionService) allocateActiveAccountCosts(views []SubscriptionView) error {
	subscriptions := make([]model.Subscription, 0, len(views))
	for _, view := range views {
		subscriptions = append(subscriptions, view.Subscription)
	}
	accounts, err := service.Store.ListAccounts()
	if err != nil {
		return err
	}
	allocatedCosts := activeAllocatedCostCentsFromAccounts(subscriptions, accounts)
	identities := newAccountIdentityIndex(accounts)
	for index := range views {
		costCents := allocatedCosts[views[index].Subscription.ID]
		identity := identities.identity(views[index].Subscription.AccountID)
		views[index].AccountSerial = identity.Serial
		views[index].AccountDisplayEmail = identity.Email
		views[index].AccountSpaceRole = identity.roleForBusinessType(views[index].Subscription.BusinessType)
		views[index].AllocatedCostYuan = cycle.FormatCents(costCents)
		views[index].AllocatedProfitYuan = cycle.FormatCents(
			countedAmountCents(views[index].Subscription) - costCents,
		)
	}
	return nil
}

func (service *SubscriptionService) activeAllocatedCostCents(
	subscriptions []model.Subscription,
) (map[int64]int64, error) {
	accounts, err := service.Store.ListAccounts()
	if err != nil {
		return nil, err
	}
	return activeAllocatedCostCentsFromAccounts(subscriptions, accounts), nil
}

func activeAllocatedCostCentsFromAccounts(
	subscriptions []model.Subscription,
	accounts []model.Account,
) map[int64]int64 {
	accountCosts := make(map[int64]int64, len(accounts))
	for _, account := range accounts {
		accountCosts[account.ID] = recurringAccountCostCents(account)
	}

	allocatedCosts := make(map[int64]int64, len(subscriptions))
	groups := make(map[string][]int64)
	groupCosts := make(map[string]int64)
	for _, subscription := range subscriptions {
		if isPlusSubscription(subscription) {
			allocatedCosts[subscription.ID] = subscription.CostCents
			continue
		}
		if subscription.IsResale {
			allocatedCosts[subscription.ID] = 0
			continue
		}
		key := fmt.Sprintf("name:%s", displayAccountName(subscription))
		useLegacyCost := true
		if subscription.AccountID > 0 {
			key = fmt.Sprintf("id:%d", subscription.AccountID)
			if accountCostCents, exists := accountCosts[subscription.AccountID]; exists {
				groupCosts[key] = accountCostCents
				useLegacyCost = false
			}
		}
		if useLegacyCost && subscription.CostCents > groupCosts[key] {
			groupCosts[key] = subscription.CostCents
		}
		groups[key] = append(groups[key], subscription.ID)
	}

	for key, subscriptionIDs := range groups {
		sort.Slice(subscriptionIDs, func(left int, right int) bool {
			return subscriptionIDs[left] < subscriptionIDs[right]
		})
		costCents := groupCosts[key]
		baseShare := costCents / int64(len(subscriptionIDs))
		remainder := costCents % int64(len(subscriptionIDs))
		for position, subscriptionID := range subscriptionIDs {
			share := baseShare
			if int64(position) < remainder {
				share++
			}
			allocatedCosts[subscriptionID] = share
		}
	}
	return allocatedCosts
}

func (service *SubscriptionService) buildView(
	subscription model.Subscription,
	now time.Time,
	lastError string,
	supplied ...accountIdentityIndex,
) (SubscriptionView, error) {
	identities, err := service.accountIdentities(supplied...)
	if err != nil {
		return SubscriptionView{}, err
	}
	paidDueDates, err := service.Store.ListPaidDueDatesForSubscription(subscription.ID)
	if err != nil {
		return SubscriptionView{}, err
	}
	multiPeriodRenewalEnds, err := service.Store.ListApprovedMultiPeriodRenewalEndDates(
		[]int64{subscription.ID},
	)
	if err != nil {
		return SubscriptionView{}, err
	}
	view, err := service.buildViewWithPaidDueDates(
		subscription,
		now,
		lastError,
		paidDueDates,
		multiPeriodRenewalEnds[subscription.ID],
	)
	if err != nil {
		return SubscriptionView{}, err
	}
	identity := identities.identity(subscription.AccountID)
	view.AccountSerial = identity.Serial
	view.AccountDisplayEmail = identity.Email
	view.AccountSpaceRole = identity.roleForBusinessType(subscription.BusinessType)
	return view, nil
}

func (service *SubscriptionService) buildViewWithPaidDueDates(
	subscription model.Subscription,
	now time.Time,
	lastError string,
	paidDueDates []string,
	multiPeriodRenewalEnds map[string]struct{},
) (SubscriptionView, error) {
	schedule, err := subscription.BillingSchedule()
	if err != nil {
		return SubscriptionView{}, err
	}
	nextDue := schedule.NextDue(now)
	lastDue, hasLastDue := schedule.LastDue(now)
	oneMonthRental := isOneMonthRental(subscription)
	var oneMonthStart time.Time
	var oneMonthEnd time.Time
	if oneMonthRental {
		oneMonthStart, oneMonthEnd, err = oneMonthRentalPeriod(subscription)
		if err != nil {
			return SubscriptionView{}, err
		}
		lastDue = oneMonthStart
		hasLastDue = true
		nextDue = oneMonthEnd
	}
	displayDue := nextDue
	cycleDays := cycle.DaysRemaining(nextDue, now)
	if hasLastDue {
		cycleDays = cycle.DaysRemaining(nextDue, lastDue)
	}

	// Drive every list/filter reminder from the first relevant unpaid period,
	// instead of from the currently selected calendar month. This keeps overdue
	// subscriptions visible after a month rollover and includes next-month dues
	// that fall within the upcoming seven-day window.
	periodStart := nextDue
	if hasLastDue {
		periodStart = lastDue
	}
	paidDueSet := make(map[string]struct{}, len(paidDueDates))
	for _, dueDate := range paidDueDates {
		paidDueSet[dueDate] = struct{}{}
	}
	_, periodStartPaid := paidDueSet[cycle.FormatDate(periodStart)]
	if oneMonthRental {
		displayDue = oneMonthEnd
	} else if !isPlusSubscription(subscription) || subscription.DueExtensionUnpaidBaseDate != "" {
		// Team rows use the effective schedule directly. Keeping the legacy
		// pre-pass here would make a non-midnight cron revisit the paid date at
		// 00:00 and then at its trigger time, exhausting the bounded search.
		displayDue, err = schedule.FirstUnpaid(now, paidDueDates, subscription.DueExtensionUnpaidBaseDate)
		if err != nil {
			return SubscriptionView{}, err
		}
	} else if len(paidDueDates) > 0 {
		// The earliest recorded bill is the beginning of trustworthy ledger
		// history. This avoids treating every period before a legacy import as
		// unpaid while still detecting gaps between recorded renewals.
		unpaidSearchStart, parseErr := time.ParseInLocation("2006-01-02", paidDueDates[0], cycle.Location)
		if parseErr != nil {
			return SubscriptionView{}, fmt.Errorf("invalid stored bill due date %q: %w", paidDueDates[0], parseErr)
		}
		// A future period may have been paid out of order while the current period
		// is still unpaid. Start no later than the current/next relevant period.
		if periodStart.Before(unpaidSearchStart) {
			unpaidSearchStart = periodStart
		}
		displayDue, err = firstUnpaidDue(schedule, unpaidSearchStart, paidDueSet)
		if err != nil {
			return SubscriptionView{}, err
		}
	} else {
		// Legacy/imported Team rows may intentionally have no initial bill. Their
		// established behavior is to start reminders at the next due occurrence;
		// Plus still treats its current rental period as unpaid.
		if isPlusSubscription(subscription) {
			displayDue = periodStart
		} else {
			displayDue = nextDue
		}
	}
	if subscription.RenewalDeferredAt != nil {
		displayDue, err = time.ParseInLocation("2006-01-02", subscription.RenewalDeferredDueDate, cycle.Location)
		if err != nil {
			return SubscriptionView{}, err
		}
	}
	// Separate one-period payments keep Team progress tied to the single billing
	// period immediately before displayDue. Consecutive bills alone do not prove
	// that the customer bought one continuous multi-period package. Only an
	// approved renewal that explicitly covered multiple periods retains the
	// wider prepaid-window denominator.
	if !isPlusSubscription(subscription) {
		progressStart := lastDue
		hasProgressStart := hasLastDue
		effectiveMultiPeriodEnds := effectiveRenewalEndDates(subscription, multiPeriodRenewalEnds)
		if _, isExplicitMultiPeriodPurchase := effectiveMultiPeriodEnds[cycle.FormatDate(displayDue)]; !isExplicitMultiPeriodPurchase {
			progressStart, hasProgressStart = schedule.LastDue(displayDue.Add(-time.Nanosecond))
		}
		if strings.TrimSpace(subscription.BoardedAt) != "" {
			boardedAt, parseErr := time.ParseInLocation(
				"2006-01-02",
				strings.TrimSpace(subscription.BoardedAt),
				cycle.Location,
			)
			if parseErr != nil {
				return SubscriptionView{}, fmt.Errorf("invalid boarded_at: %w", parseErr)
			}
			if !hasProgressStart || progressStart.Before(boardedAt) {
				progressStart = boardedAt
				hasProgressStart = true
			}
		}
		if hasProgressStart && progressStart.Before(displayDue) {
			cycleDays = cycle.DaysRemaining(displayDue, progressStart)
		}
	}
	currentPeriodStartDate := ""
	currentPeriodEndDate := ""
	currentPeriodPaid := false
	if isPlusSubscription(subscription) {
		periodEnd := nextDue
		if oneMonthRental {
			periodStart = oneMonthStart
			periodEnd = oneMonthEnd
			cycleDays = cycle.DaysRemaining(periodEnd, periodStart)
			_, periodStartPaid = paidDueSet[cycle.FormatDate(periodStart)]
		} else if !hasLastDue {
			periodEnd = schedule.NextDue(periodStart)
			cycleDays = cycle.DaysRemaining(periodEnd, periodStart)
		}
		currentPeriodStartDate = cycle.FormatDate(periodStart)
		currentPeriodEndDate = cycle.FormatDate(periodEnd)
		currentPeriodPaid = periodStartPaid
	}
	if cycleDays < 1 {
		cycleDays = 1
	}
	profitCents := countedProfitCents(subscription)
	nextPriceYuan := ""
	if subscription.NextPriceCents != nil {
		nextPriceYuan = cycle.FormatCents(*subscription.NextPriceCents)
	}
	deferredAtLabel := ""
	if subscription.RenewalDeferredAt != nil {
		deferredAtLabel = subscription.RenewalDeferredAt.In(cycle.Location).Format("2006-01-02 15:04")
	}
	archivedAtLabel := ""
	if subscription.ArchivedAt != nil {
		archivedAtLabel = subscription.ArchivedAt.In(cycle.Location).Format("2006-01-02 15:04")
	}
	seatFrozenUntilLabel := ""
	if subscription.SeatFrozenUntil != nil && subscription.SeatFrozenUntil.After(now) {
		seatFrozenUntilLabel = subscription.SeatFrozenUntil.
			In(cycle.Location).
			Format("2006-01-02 15:04")
	}
	cancellationPending := subscription.CancellationCaseID > 0 &&
		subscription.CancellationExpiresAt != nil &&
		subscription.CancellationExpiresAt.After(now)
	cancellationExpiresAtLabel := ""
	if cancellationPending {
		cancellationExpiresAtLabel = subscription.CancellationExpiresAt.In(cycle.Location).Format("2006-01-02 15:04")
	}
	return SubscriptionView{
		Subscription:               subscription,
		AccountPaused:              subscription.AccountPaused,
		RenewalDeferred:            subscription.RenewalDeferredAt != nil,
		DeferredAtLabel:            deferredAtLabel,
		PriceYuan:                  cycle.FormatCents(subscription.PricePerPersonCents),
		NextPriceYuan:              nextPriceYuan,
		NextPriceEffectiveDueDate:  subscription.NextPriceEffectiveDueDate,
		CostYuan:                   cycle.FormatCents(subscription.CostCents),
		AllocatedCostYuan:          cycle.FormatCents(subscription.CostCents),
		AgencyFeeYuan:              cycle.FormatCents(subscription.AgencyFeeCents),
		ProfitYuan:                 cycle.FormatCents(profitCents),
		AllocatedProfitYuan:        cycle.FormatCents(profitCents),
		CycleDesc:                  cycle.DescribeCron(subscription.CronExpr),
		NextDueDate:                cycle.FormatDate(displayDue),
		DaysRemaining:              cycle.DaysRemaining(displayDue, now),
		CycleDays:                  cycleDays,
		CurrentPeriodStartDate:     currentPeriodStartDate,
		CurrentPeriodEndDate:       currentPeriodEndDate,
		CurrentPeriodPaid:          currentPeriodPaid,
		ChannelLabels:              scheduledNotificationLabels(subscription),
		OffsetsText:                cycle.FormatOffsets(subscription.NotifyOffsets),
		LastError:                  lastError,
		AccountID:                  subscription.AccountID,
		AccountName:                displayAccountName(subscription),
		SeatID:                     subscription.SeatID,
		SeatName:                   subscription.SeatName,
		BoardedAt:                  subscription.BoardedAt,
		ArchivedAtLabel:            archivedAtLabel,
		SeatFrozenUntilLabel:       seatFrozenUntilLabel,
		CancellationPending:        cancellationPending,
		CancellationCaseID:         subscription.CancellationCaseID,
		CancellationExpiresAtLabel: cancellationExpiresAtLabel,
	}, nil
}

func effectiveRenewalEndDates(
	subscription model.Subscription,
	historical map[string]struct{},
) map[string]struct{} {
	if len(historical) == 0 || len(subscription.DueExtensions) == 0 {
		return historical
	}
	effective := make(map[string]struct{}, len(historical))
	for date := range historical {
		mapped := date
		for _, extension := range subscription.DueExtensions {
			if mapped == extension.PreviousEffectiveDueDate {
				mapped = extension.EffectiveDueDate
			}
		}
		effective[mapped] = struct{}{}
	}
	return effective
}

func firstUnpaidDue(
	schedule cycle.BillingSchedule,
	start time.Time,
	paidDueDates map[string]struct{},
) (time.Time, error) {
	candidate := start
	// At most every stored bill can match one schedule occurrence; one extra
	// iteration must therefore find the first gap or the next unpaid period.
	for range len(paidDueDates) + 1 {
		if _, paid := paidDueDates[cycle.FormatDate(candidate)]; !paid {
			return candidate, nil
		}
		// Bills are unique per calendar date, so one paid bill covers every cron
		// occurrence on that date. Advance to the first occurrence on a later day.
		next := schedule.NextDue(
			cycle.StartOfDay(candidate).AddDate(0, 0, 1).Add(-time.Nanosecond),
		)
		if !next.After(candidate) {
			return time.Time{}, fmt.Errorf("billing schedule did not advance after %s", cycle.FormatDate(candidate))
		}
		candidate = next
	}
	return time.Time{}, fmt.Errorf("unable to find an unpaid billing period")
}

func scheduledNotificationLabels(subscription model.Subscription) []string {
	if isOneMonthRental(subscription) {
		return []string{"IYUU 短租到期确认"}
	}
	if isPlusSubscription(subscription) {
		return []string{"IYUU 到期当天（微信人工续费）"}
	}
	labels := make([]string, 0, 2)
	for _, offset := range subscription.NotifyOffsets {
		if offset > 0 {
			labels = append(labels, "SMTP 客户邮件")
			break
		}
	}
	return append(labels, "IYUU 到期当天")
}

func scheduledNotificationLabelText(subscription model.Subscription) string {
	return strings.Join(scheduledNotificationLabels(subscription), " · ")
}

// ComputeDashboard builds KPI counters and chart series for the home page.
func (service *SubscriptionService) ComputeDashboard() (Dashboard, error) {
	subscriptions, err := service.Store.ListSubscriptions()
	if err != nil {
		return Dashboard{}, err
	}
	archivedSubscriptions, err := service.Store.ListArchivedSubscriptions()
	if err != nil {
		return Dashboard{}, err
	}
	accountRows, err := service.Store.ListAccounts()
	if err != nil {
		return Dashboard{}, err
	}
	identities := newAccountIdentityIndex(accountRows)
	var totalCostCents int64
	for _, account := range accountRows {
		totalCostCents += account.TotalCostCents
	}
	benefits, err := service.Store.ListCustomerBenefits()
	if err != nil {
		return Dashboard{}, err
	}
	for _, benefit := range benefits {
		if !benefit.IsEffectiveForReporting() {
			continue
		}
		totalCostCents += benefit.ActualCostCents
	}
	operatingExpenses, err := service.Store.ListOperatingExpenses()
	if err != nil {
		return Dashboard{}, err
	}
	totalCostCents += operatingExpenseTotal(operatingExpenses)
	bills, err := service.Store.ListBills()
	if err != nil {
		return Dashboard{}, err
	}
	subscriptionsByID := make(map[int64]model.Subscription, len(subscriptions)+len(archivedSubscriptions))
	for _, subscription := range subscriptions {
		subscriptionsByID[subscription.ID] = subscription
	}
	for _, subscription := range archivedSubscriptions {
		subscriptionsByID[subscription.ID] = subscription
	}
	var totalReceivedCents int64
	var totalAgencyFeeCents int64
	for _, bill := range bills {
		totalReceivedCents += bill.AmountCents
		if subscription, exists := subscriptionsByID[bill.SubscriptionID]; exists {
			if subscription.IsResale {
				totalAgencyFeeCents += bill.AmountCents
			}
			if isPlusSubscription(subscription) {
				totalCostCents += bill.CostCents
			}
		}
	}
	afterSalesCases, err := service.Store.ListAfterSalesCases()
	if err != nil {
		return Dashboard{}, err
	}
	var totalRefundCents int64
	for _, caseItem := range afterSalesCases {
		if caseItem.Status == model.AfterSalesStatusRefunded {
			totalRefundCents += caseItem.RefundAmountCents
		}
	}
	netRevenueCents := totalReceivedCents - totalRefundCents

	now := service.now()
	since := now.AddDate(0, 0, -30)
	notificationLogs, err := service.Store.ListNotificationActivitySince(since)
	if err != nil {
		return Dashboard{}, err
	}
	successCount := 0
	failedCount := 0
	notificationActivity := make([]NotificationActivity, 0, len(notificationLogs))
	for _, logEntry := range notificationLogs {
		subscription, exists := subscriptionsByID[logEntry.SubscriptionID]
		if !exists {
			continue
		}
		if logEntry.Status == model.NotificationStatusSuccess {
			successCount++
		} else if logEntry.Status == model.NotificationStatusFailed {
			failedCount++
		}
		notificationActivity = append(notificationActivity, NotificationActivity{
			ID:               logEntry.ID,
			SubscriptionID:   logEntry.SubscriptionID,
			SubscriptionName: subscription.Name,
			CustomerEmail:    subscription.CustomerEmail,
			CustomerWechat:   subscription.CustomerWechat,
			DueDate:          logEntry.DueDate,
			Channel:          logEntry.Channel,
			Status:           logEntry.Status,
			UpdatedAtLabel:   logEntry.UpdatedAt.In(cycle.Location).Format("2006-01-02 15:04"),
			LastError:        logEntry.LastError,
		})
	}

	amountBars := make([]AmountBar, 0, len(subscriptions))
	accountTotals := map[string]*accountAmountBucket{}

	for _, subscription := range subscriptions {
		accountName := displayAccountName(subscription)
		amountCents := countedAmountCents(subscription)
		identity := identities.identity(subscription.AccountID)
		amountBars = append(amountBars, AmountBar{
			SubscriptionID:      subscription.ID,
			Name:                subscription.Name,
			CustomerEmail:       subscription.CustomerEmail,
			AccountSerial:       identity.Serial,
			AccountDisplayEmail: identity.Email,
			AccountSpaceRole:    identity.roleForBusinessType(subscription.BusinessType),
			AccountName:         accountName,
			AmountYuan:          cycle.FormatCents(amountCents),
			AmountCents:         amountCents,
		})
		accountKey := accountAmountKey(subscription.BusinessType, subscription.AccountID, accountName)
		bucket, exists := accountTotals[accountKey]
		if !exists {
			bucket = &accountAmountBucket{
				Key:                 accountKey,
				AccountID:           subscription.AccountID,
				AccountSerial:       identity.Serial,
				AccountDisplayEmail: identity.Email,
				AccountSpaceRole:    identity.roleForBusinessType(subscription.BusinessType),
				AccountName:         accountName,
			}
			accountTotals[accountKey] = bucket
		}
		bucket.count++
		bucket.cents += amountCents
	}

	sort.Slice(amountBars, func(left int, right int) bool {
		if amountBars[left].AmountCents == amountBars[right].AmountCents {
			if amountBars[left].Name == amountBars[right].Name {
				return amountBars[left].SubscriptionID < amountBars[right].SubscriptionID
			}
			return amountBars[left].Name < amountBars[right].Name
		}
		return amountBars[left].AmountCents > amountBars[right].AmountCents
	})

	accounts := make([]AccountBreakdown, 0, len(accountTotals))
	for _, bucket := range accountTotals {
		accounts = append(accounts, AccountBreakdown{
			Key:                 bucket.Key,
			AccountID:           bucket.AccountID,
			AccountSerial:       bucket.AccountSerial,
			AccountDisplayEmail: bucket.AccountDisplayEmail,
			AccountSpaceRole:    bucket.AccountSpaceRole,
			AccountName:         bucket.AccountName,
			Type:                bucket.AccountName,
			Count:               bucket.count,
			AmountYuan:          cycle.FormatCents(bucket.cents),
			AmountCents:         bucket.cents,
		})
	}
	sort.Slice(accounts, func(left int, right int) bool {
		if accounts[left].AmountCents == accounts[right].AmountCents {
			if accounts[left].AccountName == accounts[right].AccountName {
				return accounts[left].Key < accounts[right].Key
			}
			return accounts[left].AccountName < accounts[right].AccountName
		}
		return accounts[left].AmountCents > accounts[right].AmountCents
	})

	totalProfitCents := netRevenueCents - totalCostCents
	profitMarginPercent := "—"
	if netRevenueCents > 0 {
		// One decimal percent: profit / price * 100 (integer arithmetic).
		marginTimesTen := totalProfitCents * 1000 / netRevenueCents
		negativeMargin := marginTimesTen < 0
		if negativeMargin {
			marginTimesTen = -marginTimesTen
		}
		whole := marginTimesTen / 10
		fraction := marginTimesTen % 10
		if negativeMargin {
			profitMarginPercent = fmt.Sprintf("-%d.%d%%", whole, fraction)
		} else {
			profitMarginPercent = fmt.Sprintf("%d.%d%%", whole, fraction)
		}
	}

	return Dashboard{
		SubscriptionCount:    len(subscriptions),
		ActiveCount:          len(subscriptions),
		ArchivedCount:        len(archivedSubscriptions),
		TotalAmountYuan:      cycle.FormatCents(totalReceivedCents),
		TotalRefundCents:     totalRefundCents,
		TotalRefundYuan:      cycle.FormatCents(totalRefundCents),
		NetRevenueCents:      netRevenueCents,
		NetRevenueYuan:       cycle.FormatCents(netRevenueCents),
		TotalCostCents:       totalCostCents,
		TotalCostYuan:        cycle.FormatCents(totalCostCents),
		TotalProfitYuan:      cycle.FormatCents(totalProfitCents),
		TotalProfitCents:     totalProfitCents,
		TotalAgencyFeeYuan:   cycle.FormatCents(totalAgencyFeeCents),
		ProfitMarginPercent:  profitMarginPercent,
		NotifySuccess30d:     successCount,
		NotifyFailed30d:      failedCount,
		NotificationActivity: notificationActivity,
		AmountBySubscription: amountBars,
		Accounts:             accounts,
	}, nil
}

// CreateInput is validated form input for create/update.
type CreateInput struct {
	// ExpectedUpdatedAt is the version read when opening an edit form. Required
	// by Update; ignored when creating a new subscription.
	ExpectedUpdatedAt string
	Name              string
	BusinessType      string
	PriceYuan         string
	NextPriceYuan     string
	CostYuan          string
	// IsResale marks 串货; AgencyFeeYuan is the middleman fee (may be empty/0).
	IsResale         bool
	AgencyFeeYuan    string
	CronExpr         string
	NotifyOffsetsRaw string
	Remark           string
	TradeURL         string
	CustomerEmail    string
	CustomerWechat   string
	// AccountID selects which shared account to occupy. When SeatID is 0,
	// Create/Update auto-assigns the first free seat under this account.
	AccountID int64
	// SeatID is the named seat this subscription occupies.
	// Optional on create when AccountID is set; required path for explicit assignment.
	SeatID int64
	// BoardedAt is 上车日期 as YYYY-MM-DD; empty means today (Asia/Shanghai).
	BoardedAt string
}

// Dashboard is the home-page statistics model (wide KPI + charts).
type Dashboard struct {
	SubscriptionCount    int                    `json:"subscription_count"`
	ActiveCount          int                    `json:"active_count"`
	ArchivedCount        int                    `json:"archived_count"`
	TotalAmountYuan      string                 `json:"total_amount_yuan"`
	TotalRefundCents     int64                  `json:"total_refund_cents"`
	TotalRefundYuan      string                 `json:"total_refund_yuan"`
	NetRevenueCents      int64                  `json:"net_revenue_cents"`
	NetRevenueYuan       string                 `json:"net_revenue_yuan"`
	TotalCostCents       int64                  `json:"total_cost_cents"`
	TotalCostYuan        string                 `json:"total_cost_yuan"`
	TotalProfitYuan      string                 `json:"total_profit_yuan"`
	TotalProfitCents     int64                  `json:"total_profit_cents"`
	TotalAgencyFeeYuan   string                 `json:"total_agency_fee_yuan"`
	ProfitMarginPercent  string                 `json:"profit_margin_percent"`
	NotifySuccess30d     int                    `json:"notify_success_30d"`
	NotifyFailed30d      int                    `json:"notify_failed_30d"`
	NotificationActivity []NotificationActivity `json:"notification_activity_30d"`
	AmountBySubscription []AmountBar            `json:"amount_by_subscription"`
	Accounts             []AccountBreakdown     `json:"accounts"`
}

// NotificationActivity is one recent completed scheduled notification.
type NotificationActivity struct {
	ID               int64  `json:"id"`
	SubscriptionID   int64  `json:"subscription_id"`
	SubscriptionName string `json:"subscription_name"`
	CustomerEmail    string `json:"customer_email"`
	CustomerWechat   string `json:"customer_wechat"`
	DueDate          string `json:"due_date"`
	Channel          string `json:"channel"`
	Status           string `json:"status"`
	UpdatedAtLabel   string `json:"updated_at_label"`
	LastError        string `json:"last_error"`
}

// AmountBar is one row in the amount distribution chart.
type AmountBar struct {
	SubscriptionID      int64            `json:"subscription_id"`
	Name                string           `json:"name"`
	CustomerEmail       string           `json:"customer_email"`
	AccountSerial       int64            `json:"account_serial"`
	AccountDisplayEmail string           `json:"account_display_email"`
	AccountSpaceRole    AccountSpaceRole `json:"account_space_role"`
	AccountName         string           `json:"account_name"`
	AmountYuan          string           `json:"amount_yuan"`
	AmountCents         int64            `json:"amount_cents"`
}

// AccountBreakdown is one slice in the account chart.
type AccountBreakdown struct {
	Key                 string           `json:"key"`
	AccountID           int64            `json:"account_id"`
	AccountSerial       int64            `json:"account_serial"`
	AccountDisplayEmail string           `json:"account_display_email"`
	AccountSpaceRole    AccountSpaceRole `json:"account_space_role"`
	AccountName         string           `json:"account_name"`
	// Type is a legacy alias of AccountName retained for export compatibility.
	Type        string `json:"type"`
	Count       int    `json:"count"`
	AmountYuan  string `json:"amount_yuan"`
	AmountCents int64  `json:"amount_cents"`
}

type accountAmountBucket struct {
	Key                 string
	AccountID           int64
	AccountSerial       int64
	AccountDisplayEmail string
	AccountSpaceRole    AccountSpaceRole
	AccountName         string
	count               int
	cents               int64
}

func accountAmountKey(businessType string, accountID int64, accountName string) string {
	if businessType == model.SubscriptionBusinessPlus {
		return "business:plus"
	}
	if accountID > 0 {
		return fmt.Sprintf("account:%d", accountID)
	}
	return "legacy:" + strings.ToLower(strings.TrimSpace(accountName))
}

// Create validates and inserts a subscription.
func (service *SubscriptionService) Create(input CreateInput) (int64, error) {
	subscription, err := service.parseInput(input, 0)
	if err != nil {
		return 0, err
	}
	if subscription.NextPriceCents != nil {
		return 0, fmt.Errorf("请先创建订阅，再在编辑中安排下周期调价")
	}
	subscriptionID, err := service.Store.CreateSubscription(subscription)
	if err != nil {
		return 0, publicSubscriptionMutationError(err)
	}
	return subscriptionID, nil
}

// CreateWithInitialBill creates a subscription from the operator form/import flow
// and records the first billing period as paid.
func (service *SubscriptionService) CreateWithInitialBill(input CreateInput) (int64, error) {
	subscription, err := service.parseInput(input, 0)
	if err != nil {
		return 0, err
	}
	if subscription.NextPriceCents != nil {
		return 0, fmt.Errorf("请先创建订阅，再在编辑中安排下周期调价")
	}
	initialDueDate, err := initialBillDueDate(subscription)
	if err != nil {
		return 0, err
	}
	subscriptionID, err := service.Store.CreateSubscriptionWithInitialBill(
		subscription,
		initialDueDate,
		billDefaultAmountCents(subscription),
	)
	if err != nil {
		return 0, publicSubscriptionMutationError(err)
	}
	return subscriptionID, nil
}

func initialBillDueDate(subscription model.Subscription) (string, error) {
	schedule, err := subscription.BillingSchedule()
	if err != nil {
		return "", err
	}
	boardedAt, err := time.ParseInLocation("2006-01-02", subscription.BoardedAt, cycle.Location)
	if err != nil {
		return "", fmt.Errorf("invalid boarded_at: %w", err)
	}
	dueAt := schedule.NextDue(cycle.StartOfDay(boardedAt).Add(-time.Nanosecond))
	return cycle.FormatDate(dueAt), nil
}

// Update validates and updates a subscription.
func (service *SubscriptionService) Update(subscriptionID int64, input CreateInput) error {
	service.dueNotificationMu.Lock()
	defer service.dueNotificationMu.Unlock()
	expectedUpdatedAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(input.ExpectedUpdatedAt))
	if err != nil || expectedUpdatedAt.IsZero() {
		return db.ErrSubscriptionStateChanged
	}
	previous, err := service.Store.GetSubscription(subscriptionID)
	if err != nil {
		return err
	}
	// Reject stale forms before computing prices or schedules from the current
	// row. The Store also checks this same client version atomically at write time.
	if !previous.UpdatedAt.Equal(expectedUpdatedAt) {
		return db.ErrSubscriptionStateChanged
	}
	if err := service.ensureNoPendingAfterSales(subscriptionID, "编辑"); err != nil {
		return err
	}
	subscription, err := service.parseInput(input, subscriptionID)
	if err != nil {
		return err
	}
	// Resale fields are no longer editable, but legacy rows keep their original
	// accounting semantics so editing an unrelated field cannot rewrite history.
	if previous.IsResale {
		subscription.IsResale = true
		subscription.AgencyFeeCents = previous.AgencyFeeCents
	}
	subscription.ID = subscriptionID
	subscription.UpdatedAt = expectedUpdatedAt
	subscription.DueExtensions = previous.DueExtensions
	scheduleChanged :=
		(strings.TrimSpace(previous.BoardedAt) != strings.TrimSpace(subscription.BoardedAt) ||
			strings.TrimSpace(previous.CronExpr) != strings.TrimSpace(subscription.CronExpr))
	if scheduleChanged && len(previous.DueExtensions) > 0 {
		return fmt.Errorf("该订阅已发放延期，为保护赠送时长不能修改开始日期或计费周期")
	}
	if err := service.configureNextPrice(previous, &subscription, scheduleChanged); err != nil {
		return err
	}
	previousBillAmount := billDefaultAmountCents(previous)
	newBillAmount := billDefaultAmountCents(subscription)
	previousBillCost := billDefaultCostCents(previous)
	newBillCost := billDefaultCostCents(subscription)
	financialsChanged := previousBillAmount != newBillAmount ||
		previousBillCost != newBillCost ||
		previous.IsResale != subscription.IsResale
	emails := service.priceBenefitEmailBatch(previous, subscription)
	var updateErr error
	if scheduleChanged {
		billCount, err := service.Store.CountBillsForSubscription(subscriptionID)
		if err != nil {
			return err
		}
		switch billCount {
		case 0:
			updateErr = service.Store.UpdateSubscription(subscription, emails)
		case 1:
			oldDueDate, err := initialBillDueDate(previous)
			if err != nil {
				return err
			}
			newDueDate, err := initialBillDueDate(subscription)
			if err != nil {
				return err
			}
			updateErr = service.Store.UpdateSubscriptionAndMoveInitialBill(
				subscription,
				oldDueDate,
				newDueDate,
				newBillAmount,
				newBillCost,
				emails,
			)
		default:
			return fmt.Errorf("该订阅已有多期账单，为保护历史收入，不能直接修改开始日期或计费周期")
		}
	} else if financialsChanged {
		currentDueDate, err := currentPeriodBillDueDate(subscription, service.now())
		if err != nil {
			return err
		}
		updateErr = service.Store.UpdateSubscriptionAndSyncBill(
			subscription,
			currentDueDate,
			newBillAmount,
			newBillCost,
			emails,
		)
	} else {
		updateErr = service.Store.UpdateSubscription(subscription, emails)
	}
	if updateErr != nil {
		return publicSubscriptionMutationError(updateErr)
	}
	return nil
}

func (service *SubscriptionService) configureNextPrice(
	previous model.Subscription,
	subscription *model.Subscription,
	scheduleChanged bool,
) error {
	if subscription.NextPriceCents == nil {
		subscription.NextPriceEffectiveDueDate = ""
		return nil
	}
	if *subscription.NextPriceCents <= 0 {
		return fmt.Errorf("下周期价格必须大于 0")
	}
	if previous.IsResale {
		return fmt.Errorf("历史代订记录不能安排下周期调价")
	}
	if isOneMonthRental(*subscription) {
		return fmt.Errorf("单月短租没有下一续租周期，不能安排调价")
	}
	if *subscription.NextPriceCents == subscription.PricePerPersonCents {
		return fmt.Errorf("下周期价格与当前价格相同，无需安排调价")
	}
	if !scheduleChanged &&
		previous.NextPriceCents != nil &&
		*previous.NextPriceCents == *subscription.NextPriceCents &&
		strings.TrimSpace(previous.NextPriceEffectiveDueDate) != "" {
		subscription.NextPriceEffectiveDueDate = previous.NextPriceEffectiveDueDate
		return nil
	}
	if scheduleChanged {
		billCount, err := service.Store.CountBillsForSubscription(subscription.ID)
		if err != nil {
			return err
		}
		if billCount == 1 {
			firstDueDate, err := initialBillDueDate(*subscription)
			if err != nil {
				return err
			}
			firstDue, err := time.ParseInLocation("2006-01-02", firstDueDate, cycle.Location)
			if err != nil {
				return err
			}
			schedule, err := subscription.BillingSchedule()
			if err != nil {
				return err
			}
			// The initial bill covers its whole calendar date, including schedules
			// with more than one cron occurrence that day.
			firstRenewalDue := schedule.NextDue(
				cycle.StartOfDay(firstDue).AddDate(0, 0, 1).Add(-time.Nanosecond),
			)
			firstDueTodayOrLater := schedule.NextDue(
				cycle.StartOfDay(service.now().In(cycle.Location)).Add(-time.Nanosecond),
			)
			if firstRenewalDue.Before(firstDueTodayOrLater) {
				firstRenewalDue = firstDueTodayOrLater
			}
			subscription.NextPriceEffectiveDueDate = cycle.FormatDate(firstRenewalDue)
			return nil
		}
	}
	effectiveDueDate, err := service.nextPriceEffectiveDueDate(*subscription, service.now())
	if err != nil {
		return err
	}
	if effectiveDueDate == "" {
		return fmt.Errorf("暂时无法确定下一个续费周期，请检查开始日期和计费周期")
	}
	subscription.NextPriceEffectiveDueDate = effectiveDueDate
	return nil
}

func (service *SubscriptionService) nextPriceEffectiveDueDate(
	subscription model.Subscription,
	now time.Time,
) (string, error) {
	schedule, err := subscription.BillingSchedule()
	if err != nil {
		return "", err
	}
	paidDueDates, err := service.Store.ListPaidDueDatesForSubscription(subscription.ID)
	if err != nil {
		return "", err
	}
	paidDueSet := make(map[string]struct{}, len(paidDueDates))
	for _, dueDate := range paidDueDates {
		paidDueSet[strings.TrimSpace(dueDate)] = struct{}{}
	}
	// NextDue is strict, so start immediately before today's date boundary.
	// That includes a renewal due today without making a newly scheduled price
	// retroactive to an older unpaid gap.
	firstDueTodayOrLater := schedule.NextDue(
		cycle.StartOfDay(now.In(cycle.Location)).Add(-time.Nanosecond),
	)
	due, err := firstUnpaidDue(schedule, firstDueTodayOrLater, paidDueSet)
	if err != nil {
		return "", err
	}
	// The renewal due today is still the next renewal while it remains unpaid;
	// every prepaid period is skipped without changing historical bills.
	return cycle.FormatDate(due), nil
}

// NormalizeScheduledNextPriceEffectiveDates repairs records created by older
// goal-center logic that postponed a confirmed "next price" by one or more
// billing periods to enforce a notice window. Repricing eligibility controls
// when an adjustment may be proposed; once confirmed, the price belongs to the
// immediately following billing period and is never retroactive.
func (service *SubscriptionService) NormalizeScheduledNextPriceEffectiveDates() (int, error) {
	subscriptions, err := service.Store.ListSubscriptions()
	if err != nil {
		return 0, err
	}
	repaired := 0
	for _, subscription := range subscriptions {
		if subscription.NextPriceCents == nil {
			continue
		}
		immediateDueDate, dueErr := service.nextPriceEffectiveDueDate(subscription, service.now())
		if dueErr != nil {
			return repaired, fmt.Errorf("订阅 %d 无法校正下期价格生效日: %w", subscription.ID, dueErr)
		}
		storedDueDate := strings.TrimSpace(subscription.NextPriceEffectiveDueDate)
		if immediateDueDate == "" {
			continue
		}
		// Preserve an earlier date because it may represent an overdue unpaid
		// period. For current/future dates, skip every already-paid period so a
		// legitimate prepaid window is not mistaken for legacy postponement.
		if storedDueDate != "" && storedDueDate < immediateDueDate {
			continue
		}
		intendedDueDate := immediateDueDate
		if intendedDueDate == "" || storedDueDate == intendedDueDate {
			continue
		}
		updated, updateErr := service.Store.CorrectNextPriceEffectiveDueDate(
			subscription.ID,
			storedDueDate,
			intendedDueDate,
			subscription.UpdatedAt,
		)
		if updateErr != nil {
			return repaired, updateErr
		}
		if updated {
			repaired++
		}
	}
	return repaired, nil
}

func currentPeriodBillDueDate(subscription model.Subscription, now time.Time) (string, error) {
	schedule, err := subscription.BillingSchedule()
	if err != nil {
		return "", err
	}
	lastDue, found := schedule.LastDue(now)
	if found {
		return cycle.FormatDate(lastDue), nil
	}
	// A newly created subscription can have a paid first period whose due date
	// is still in the future. Price/cost corrections must target that bill too.
	return initialBillDueDate(subscription)
}

// DeleteMistakenTeamRegistration reverses an incorrectly entered active Team
// customer without creating a cancellation, seat freeze, or after-sales case.
func (service *SubscriptionService) DeleteMistakenTeamRegistration(subscriptionID int64) error {
	service.dueNotificationMu.Lock()
	defer service.dueNotificationMu.Unlock()
	err := service.Store.DeleteMistakenTeamSubscription(subscriptionID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("Team 用户不存在或已被删除")
	case errors.Is(err, db.ErrMistakenSubscriptionNotActive):
		return fmt.Errorf("已下车记录不能按误登记删除")
	case errors.Is(err, db.ErrMistakenSubscriptionNotTeam):
		return fmt.Errorf("这里只能删除误登记的 Team 用户")
	case errors.Is(err, db.ErrMistakenSubscriptionHasAfterSales):
		return fmt.Errorf("该用户已有售后记录，为保护退款与处理历史不能删除")
	case errors.Is(err, db.ErrSubscriptionFinancialStateChanged):
		return fmt.Errorf("用户数据刚刚发生变化，请刷新后重试")
	default:
		return err
	}
}

// SoftDeleteArchived soft-deletes an archived subscription only when it has no
// bills and its original seat is no longer in the cancellation freeze window.
func (service *SubscriptionService) SoftDeleteArchived(subscriptionID int64) error {
	subscription, err := service.Store.GetSubscriptionIncludingArchived(subscriptionID)
	if err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("订阅不存在或已删除")
		}
		return err
	}
	if subscription.ArchivedAt == nil {
		return fmt.Errorf("只能伪删除已下车的订阅；请先下车归档")
	}
	now := service.now()
	if subscription.SeatFrozenUntil != nil && subscription.SeatFrozenUntil.After(now) {
		return fmt.Errorf(
			"原车位冻结至 %s，冻结结束后才能删除记录",
			subscription.SeatFrozenUntil.In(cycle.Location).Format("2006-01-02 15:04"),
		)
	}
	afterSalesCount, err := service.Store.CountAfterSalesCasesBySubscription(subscriptionID)
	if err != nil {
		return err
	}
	if afterSalesCount > 0 {
		return fmt.Errorf("该订阅仍关联 %d 条售后记录，为保留退款与处理历史不能删除", afterSalesCount)
	}

	billCount, err := service.Store.CountBillsForSubscription(subscriptionID)
	if err != nil {
		return err
	}
	if billCount > 0 {
		return fmt.Errorf("仍有 %d 笔关联账单，无法删除；请先在账单页取消对应「已交费」或处理账单", billCount)
	}

	if err := service.Store.SoftDeleteArchivedSubscription(subscriptionID, now); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("订阅不存在、未下车或已删除")
		}
		return err
	}
	return nil
}

// Archive marks a subscription as 下车 (archived): leaves list and scheduler, bills remain.
func (service *SubscriptionService) Archive(subscriptionID int64) error {
	if err := service.ensureNoPendingAfterSales(subscriptionID, "下车归档"); err != nil {
		return err
	}
	if err := service.Store.ArchiveSubscription(subscriptionID); err != nil {
		return publicSubscriptionMutationError(err)
	}
	return nil
}

func (service *SubscriptionService) archiveNaturalExpiry(
	subscription model.Subscription,
	archivedAt time.Time,
) (bool, error) {
	if isPlusSubscription(subscription) {
		return false, publicSubscriptionMutationError(service.Store.ArchiveExpiredSubscription(subscription, archivedAt, nil))
	}
	if err := service.ensureNoPendingAfterSales(subscription.ID, "到期归档"); err != nil {
		return false, err
	}
	freezeDays, err := service.GetSeatFreezeDays()
	if err != nil {
		return false, err
	}
	freezeUntil := archivedAt.AddDate(0, 0, freezeDays)
	if err := service.Store.ArchiveExpiredSubscription(
		subscription,
		archivedAt,
		&freezeUntil,
	); err != nil {
		return false, publicSubscriptionMutationError(err)
	}
	archived, err := service.Store.GetSubscriptionIncludingArchived(subscription.ID)
	if err != nil {
		return false, err
	}
	return archived.SeatFrozenUntil != nil && archived.SeatFrozenUntil.After(archivedAt), nil
}

// CompleteOneMonthRental archives a naturally expired one-month Plus rental
// without creating an after-sales refund case.
func (service *SubscriptionService) CompleteOneMonthRental(subscriptionID int64) error {
	subscription, err := service.Store.GetSubscription(subscriptionID)
	if err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("出租记录不存在或已经结束")
		}
		return err
	}
	if !isOneMonthRental(subscription) {
		return fmt.Errorf("只有单月短租可以直接确认到期结束")
	}
	_, periodEnd, err := oneMonthRentalPeriod(subscription)
	if err != nil {
		return err
	}
	now := service.now()
	if cycle.StartOfDay(now).Before(periodEnd) {
		return fmt.Errorf("该短租将在 %s 到期；提前结束请走售后处理", cycle.FormatDate(periodEnd))
	}
	return publicSubscriptionMutationError(service.Store.ArchiveExpiredSubscription(subscription, now, nil))
}

// Copy duplicates an active or archived subscription as a new active subscription.
// targetSeatID must be a free seat; historical bills and notification logs are not copied.
func (service *SubscriptionService) Copy(subscriptionID int64, targetSeatID int64) (int64, error) {
	source, err := service.Store.GetSubscriptionIncludingArchived(subscriptionID)
	if err != nil {
		return 0, err
	}
	if isPlusSubscription(source) {
		return 0, fmt.Errorf("Plus 出租不能复制到 Team 车位，请从仪表盘新建 Plus 出租")
	}
	if err := service.ensureNoPendingAfterSales(subscriptionID, "复制"); err != nil {
		return 0, err
	}
	if targetSeatID <= 0 {
		return 0, fmt.Errorf("请选择空闲车位")
	}
	seat, err := service.Store.GetSeat(targetSeatID)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, fmt.Errorf("车位不存在")
		}
		return 0, err
	}
	if err := service.ensureSeatAvailable(targetSeatID, 0); err != nil {
		return 0, err
	}
	account, err := service.Store.GetAccount(seat.AccountID)
	if err != nil {
		return 0, err
	}
	if account.BannedAt != "" || account.Paused {
		return 0, fmt.Errorf("该账号已暂停或封禁，不能再分配新用户")
	}

	copyName := strings.TrimSpace(source.Name)
	if copyName == "" {
		copyName = "未命名"
	}
	if !strings.HasSuffix(copyName, "（副本）") {
		copyName = copyName + "（副本）"
	}
	copiedSubscriptionID, err := service.Store.CreateSubscription(model.Subscription{
		Name:                copyName,
		BusinessType:        source.BusinessType,
		PricePerPersonCents: source.PricePerPersonCents,
		CostCents:           source.CostCents,
		IsResale:            source.IsResale,
		AgencyFeeCents:      source.AgencyFeeCents,
		CronExpr:            source.CronExpr,
		NotifyOffsets:       append([]int(nil), source.NotifyOffsets...),
		// Legacy column retained for schema compatibility; sends use global settings.
		Channels:         append([]string(nil), model.DefaultEnabledChannels...),
		Remark:           source.Remark,
		TradeURL:         source.TradeURL,
		CustomerEmail:    source.CustomerEmail,
		CustomerWechat:   source.CustomerWechat,
		SeatID:           targetSeatID,
		AccountID:        seat.AccountID,
		AccountName:      account.Name,
		SeatName:         seat.Name,
		SubscriptionType: account.Name,
		// Keep source 上车日期 so the same due schedule still appears on the calendar.
		// Resetting to "today" would hide this month's already-passed due dates.
		BoardedAt: source.BoardedAt,
	})
	if err != nil {
		return 0, publicSubscriptionMutationError(err)
	}
	return copiedSubscriptionID, nil
}

func publicSubscriptionMutationError(err error) error {
	if errors.Is(err, db.ErrSubscriptionStateChanged) {
		return db.ErrSubscriptionStateChanged
	}
	if errors.Is(err, db.ErrCustomerBenefitAlreadyRecorded) {
		return fmt.Errorf("该客户近期已发放福利，不能重复安排降价")
	}
	if errors.Is(err, db.ErrSeatReferenceMissing) {
		return fmt.Errorf("所选车位已不存在，请刷新后选择其他车位")
	}
	if errors.Is(err, db.ErrSeatReferenced) {
		return fmt.Errorf("该车位已有订阅历史，不能删除")
	}
	if errors.Is(err, db.ErrActiveSeatOccupied) {
		return fmt.Errorf("所选车位已被其他活跃订阅占用，请刷新后重试")
	}
	if errors.Is(err, db.ErrSubscriptionHasPendingAfterSales) {
		return fmt.Errorf("该订阅正在等待售后处理，暂时不能修改")
	}
	if errors.Is(err, db.ErrBillHasAfterSalesCase) {
		return fmt.Errorf("当前首期账单已关联售后记录，不能修改开始日期或计费周期")
	}
	if errors.Is(err, db.ErrBillOccurrenceConflict) {
		return fmt.Errorf("修改后的账期已有账单，不能合并或重复计费")
	}
	if errors.Is(err, db.ErrInitialBillNotMovable) {
		return fmt.Errorf("首期账单与当前计费周期不一致，请先检查账单记录")
	}
	return err
}

func (service *SubscriptionService) ensureNoPendingAfterSales(subscriptionID int64, action string) error {
	pendingCount, err := service.Store.CountPendingAfterSalesCasesBySubscription(subscriptionID)
	if err != nil {
		return err
	}
	if pendingCount > 0 {
		return fmt.Errorf("该订阅正在等待售后处理，暂时不能%s", action)
	}
	return nil
}

// ListArchivedView returns archived subscriptions for the 已下车 tab.
func (service *SubscriptionService) ListArchivedView() ([]SubscriptionView, error) {
	subscriptions, err := service.Store.ListArchivedSubscriptions()
	if err != nil {
		return nil, err
	}
	accounts, err := service.Store.ListAccounts()
	if err != nil {
		return nil, err
	}
	identities := newAccountIdentityIndex(accounts)
	multiPeriodRenewalEnds, err := service.Store.ListApprovedMultiPeriodRenewalEndDates(
		subscriptionIDsForProgress(subscriptions),
	)
	if err != nil {
		return nil, err
	}
	now := service.now()
	views := make([]SubscriptionView, 0, len(subscriptions))
	for _, subscription := range subscriptions {
		paidDueDates, err := service.Store.ListPaidDueDatesForSubscription(subscription.ID)
		if err != nil {
			return nil, err
		}
		view, err := service.buildViewWithPaidDueDates(
			subscription,
			now,
			"",
			paidDueDates,
			multiPeriodRenewalEnds[subscription.ID],
		)
		if err != nil {
			return nil, err
		}
		identity := identities.identity(subscription.AccountID)
		view.AccountSerial = identity.Serial
		view.AccountDisplayEmail = identity.Email
		view.AccountSpaceRole = identity.roleForBusinessType(subscription.BusinessType)
		billCount, err := service.Store.CountBillsForSubscription(subscription.ID)
		if err != nil {
			return nil, err
		}
		afterSalesCount, err := service.Store.CountAfterSalesCasesBySubscription(subscription.ID)
		if err != nil {
			return nil, err
		}
		view.BillCount = billCount
		view.CanSoftDelete = billCount == 0 && afterSalesCount == 0 &&
			(subscription.SeatFrozenUntil == nil || !subscription.SeatFrozenUntil.After(now))
		views = append(views, view)
	}
	return views, nil
}

// Get returns one subscription.
func (service *SubscriptionService) Get(subscriptionID int64) (model.Subscription, error) {
	return service.Store.GetSubscription(subscriptionID)
}

func displayAccountName(subscription model.Subscription) string {
	if isPlusSubscription(subscription) {
		return "Plus 出租"
	}
	if name := strings.TrimSpace(subscription.AccountName); name != "" {
		return name
	}
	if name := strings.TrimSpace(subscription.SubscriptionType); name != "" {
		return name
	}
	return model.UnclassifiedAccountName
}

func (service *SubscriptionService) parseInput(input CreateInput, existingSubscriptionID int64) (model.Subscription, error) {
	businessType, err := normalizeBusinessType(input.BusinessType)
	if err != nil {
		return model.Subscription{}, err
	}
	plusRental := businessType == model.SubscriptionBusinessPlus
	cents, err := cycle.ParseYuanToCents(input.PriceYuan)
	if err != nil {
		return model.Subscription{}, fmt.Errorf("人均价格无效: %w", err)
	}
	var nextPriceCents *int64
	if strings.TrimSpace(input.NextPriceYuan) != "" {
		value, parseErr := cycle.ParseYuanToCents(input.NextPriceYuan)
		if parseErr != nil {
			return model.Subscription{}, fmt.Errorf("下周期价格无效: %w", parseErr)
		}
		nextPriceCents = &value
	}
	costCents := int64(0)
	if strings.TrimSpace(input.CostYuan) != "" {
		costCents, err = cycle.ParseYuanToCents(input.CostYuan)
		if err != nil {
			return model.Subscription{}, fmt.Errorf("成本价无效: %w", err)
		}
	}
	agencyFeeCents := int64(0)
	if !plusRental && strings.TrimSpace(input.AgencyFeeYuan) != "" {
		agencyFeeCents, err = cycle.ParseYuanToCents(input.AgencyFeeYuan)
		if err != nil {
			return model.Subscription{}, fmt.Errorf("中介费无效: %w", err)
		}
	}
	offsets := []int{}
	if !plusRental {
		offsets, err = cycle.ParseOffsets(input.NotifyOffsetsRaw)
		if err != nil {
			return model.Subscription{}, err
		}
	}
	customerEmail, err := normalizeCustomerEmail(input.CustomerEmail)
	if err != nil {
		return model.Subscription{}, err
	}
	if plusRental && customerEmail == "" {
		return model.Subscription{}, fmt.Errorf("Plus 出租必须填写出租账号邮箱")
	}
	customerWechat := strings.TrimSpace(input.CustomerWechat)
	if plusRental && customerWechat == "" {
		return model.Subscription{}, fmt.Errorf("Plus 出租必须填写客户微信，方便到期后人工联系续费")
	}

	name := strings.TrimSpace(input.Name)
	seatID := int64(0)
	accountID := int64(0)
	accountName := ""
	seatName := ""
	subscriptionType := "Plus 出租"
	if plusRental {
		if name == "" {
			return model.Subscription{}, fmt.Errorf("Plus 出租必须填写客户名称")
		}
	} else {
		seatID, err = service.resolveSeatID(input.AccountID, input.SeatID, existingSubscriptionID)
		if err != nil {
			return model.Subscription{}, err
		}
		seat, seatErr := service.Store.GetSeat(seatID)
		if seatErr != nil {
			if seatErr == sql.ErrNoRows {
				return model.Subscription{}, fmt.Errorf("车位不存在")
			}
			return model.Subscription{}, seatErr
		}
		if err := service.ensureSeatAvailable(seatID, existingSubscriptionID); err != nil {
			return model.Subscription{}, err
		}
		account, accountErr := service.Store.GetAccount(seat.AccountID)
		if accountErr != nil {
			return model.Subscription{}, accountErr
		}
		if account.BannedAt != "" || account.Paused {
			keepsExistingSeat := false
			if existingSubscriptionID > 0 {
				existing, existingErr := service.Store.GetSubscription(existingSubscriptionID)
				if existingErr == nil && existing.SeatID == seat.ID {
					keepsExistingSeat = true
				}
			}
			if !keepsExistingSeat {
				return model.Subscription{}, fmt.Errorf("该账号已暂停或封禁，不能再分配新用户")
			}
		}
		if strings.TrimSpace(input.CostYuan) == "" {
			costCents = account.CostCents
		}
		if name == "" {
			name, err = service.defaultSubscriptionName(account, existingSubscriptionID)
			if err != nil {
				return model.Subscription{}, err
			}
		}
		accountID = seat.AccountID
		accountName = account.Name
		seatName = seat.Name
		subscriptionType = account.Name
	}

	boardedAt := strings.TrimSpace(input.BoardedAt)
	if boardedAt == "" {
		boardedAt = cycle.FormatDate(service.now())
	} else {
		if _, err := time.ParseInLocation("2006-01-02", boardedAt, cycle.Location); err != nil {
			return model.Subscription{}, fmt.Errorf("上车日期无效，请使用 YYYY-MM-DD")
		}
	}
	cronExpr := strings.TrimSpace(input.CronExpr)
	if cycle.IsOneMonthRentalExpression(cronExpr) {
		if !plusRental {
			return model.Subscription{}, fmt.Errorf("仅 Plus 出租支持单月短租")
		}
		cronExpr = cycle.OneMonthRentalExpression
	}
	if _, err := cycle.ParseBillingSchedule(cronExpr, boardedAt); err != nil {
		return model.Subscription{}, err
	}
	return model.Subscription{
		Name:                name,
		BusinessType:        businessType,
		PricePerPersonCents: cents,
		NextPriceCents:      nextPriceCents,
		CostCents:           costCents,
		IsResale:            input.IsResale && !plusRental,
		AgencyFeeCents:      agencyFeeCents,
		CronExpr:            cronExpr,
		NotifyOffsets:       offsets,
		// Legacy column retained for schema compatibility; sends use global settings.
		Channels:         append([]string(nil), model.DefaultEnabledChannels...),
		Remark:           strings.TrimSpace(input.Remark),
		TradeURL:         strings.TrimSpace(input.TradeURL),
		CustomerEmail:    customerEmail,
		CustomerWechat:   customerWechat,
		SeatID:           seatID,
		AccountID:        accountID,
		AccountName:      accountName,
		SeatName:         seatName,
		SubscriptionType: subscriptionType,
		BoardedAt:        boardedAt,
	}, nil
}

func normalizeBusinessType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", model.SubscriptionBusinessTeam:
		return model.SubscriptionBusinessTeam, nil
	case model.SubscriptionBusinessPlus:
		return model.SubscriptionBusinessPlus, nil
	default:
		return "", fmt.Errorf("不支持的业务类型")
	}
}

func isPlusSubscription(subscription model.Subscription) bool {
	return strings.EqualFold(strings.TrimSpace(subscription.BusinessType), model.SubscriptionBusinessPlus)
}

func isOneMonthRental(subscription model.Subscription) bool {
	return isPlusSubscription(subscription) && cycle.IsOneMonthRentalExpression(subscription.CronExpr)
}

func oneMonthRentalPeriod(subscription model.Subscription) (time.Time, time.Time, error) {
	if !isOneMonthRental(subscription) {
		return time.Time{}, time.Time{}, fmt.Errorf("该订阅不是单月短租")
	}
	startedAt, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(subscription.BoardedAt), cycle.Location)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid boarded_at: %w", err)
	}
	startedAt = cycle.StartOfDay(startedAt)
	schedule, err := subscription.BillingSchedule()
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return startedAt, schedule.EffectiveDue(startedAt.AddDate(0, 0, 30)), nil
}

// countedAmountCents is the amount that contributes to dashboard total amount.
func countedAmountCents(subscription model.Subscription) int64 {
	if subscription.IsResale {
		return subscription.AgencyFeeCents
	}
	return subscription.PricePerPersonCents
}

// countedProfitCents is the amount that contributes to dashboard / card profit.
func countedProfitCents(subscription model.Subscription) int64 {
	if subscription.IsResale {
		return subscription.AgencyFeeCents
	}
	return subscription.PricePerPersonCents - subscription.CostCents
}

// billDefaultAmountCents is the default bill amount when marking a due as paid.
func billDefaultAmountCents(subscription model.Subscription) int64 {
	if subscription.IsResale {
		return subscription.AgencyFeeCents
	}
	return subscription.PricePerPersonCents
}

func billAmountCentsForDueDate(subscription model.Subscription, dueDate string) int64 {
	if subscription.IsResale {
		return subscription.AgencyFeeCents
	}
	if subscription.NextPriceCents != nil &&
		strings.TrimSpace(subscription.NextPriceEffectiveDueDate) != "" &&
		strings.TrimSpace(dueDate) >= strings.TrimSpace(subscription.NextPriceEffectiveDueDate) {
		return *subscription.NextPriceCents
	}
	return subscription.PricePerPersonCents
}

func nextPriceAppliesForDueDate(subscription model.Subscription, dueDate string) bool {
	return !subscription.IsResale &&
		subscription.NextPriceCents != nil &&
		strings.TrimSpace(subscription.NextPriceEffectiveDueDate) != "" &&
		strings.TrimSpace(dueDate) >= strings.TrimSpace(subscription.NextPriceEffectiveDueDate)
}

func priceIncreaseAppliesForDueDate(subscription model.Subscription, dueDate string) bool {
	return nextPriceAppliesForDueDate(subscription, dueDate) &&
		subscription.NextPriceCents != nil &&
		*subscription.NextPriceCents > subscription.PricePerPersonCents
}

func priceDecreaseAppliesForDueDate(subscription model.Subscription, dueDate string) bool {
	return nextPriceAppliesForDueDate(subscription, dueDate) &&
		subscription.NextPriceCents != nil &&
		*subscription.NextPriceCents < subscription.PricePerPersonCents
}

func priceChangeAppliesForDueDate(subscription model.Subscription, dueDate string) bool {
	return priceIncreaseAppliesForDueDate(subscription, dueDate) ||
		priceDecreaseAppliesForDueDate(subscription, dueDate)
}

func billDefaultCostCents(subscription model.Subscription) int64 {
	if isPlusSubscription(subscription) && subscription.CostCents > 0 {
		return subscription.CostCents
	}
	return 0
}

func normalizeCustomerEmail(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	address, err := mail.ParseAddress(raw)
	if err != nil {
		return "", fmt.Errorf("客户邮箱无效")
	}
	return strings.TrimSpace(address.Address), nil
}

func (service *SubscriptionService) defaultSubscriptionName(account model.Account, existingSubscriptionID int64) (string, error) {
	used, err := service.Store.CountActiveSubscriptionsByAccount(account.ID)
	if err != nil {
		return "", err
	}
	index := used + 1
	if existingSubscriptionID > 0 {
		// Editing without a name: keep ordinal stable relative to current occupancy.
		index = used
		if index < 1 {
			index = 1
		}
	}
	return fmt.Sprintf("%s-%d", strings.TrimSpace(account.Name), index), nil
}

// resolveSeatID picks an explicit seat or the first free seat under the account.
func (service *SubscriptionService) resolveSeatID(accountID, seatID, existingSubscriptionID int64) (int64, error) {
	if seatID > 0 {
		if accountID <= 0 {
			return seatID, nil
		}
		seat, err := service.Store.GetSeat(seatID)
		if err != nil {
			if err == sql.ErrNoRows {
				return 0, fmt.Errorf("车位不存在")
			}
			return 0, err
		}
		if seat.AccountID != accountID {
			// Account changed in the form; ignore the stale seat and pick a free one.
			return service.pickFreeSeat(accountID, existingSubscriptionID)
		}
		return seatID, nil
	}
	if accountID <= 0 {
		return 0, fmt.Errorf("请选择所属账号")
	}
	return service.pickFreeSeat(accountID, existingSubscriptionID)
}

// pickFreeSeat returns the first free seat under accountID (treating existingSubscriptionID as free).
func (service *SubscriptionService) pickFreeSeat(accountID, existingSubscriptionID int64) (int64, error) {
	freeSeats, err := service.Store.ListFreeSeatsAt(accountID, existingSubscriptionID, service.now())
	if err != nil {
		return 0, err
	}
	if len(freeSeats) == 0 {
		return 0, fmt.Errorf("该账号没有空闲车位")
	}
	return freeSeats[0].ID, nil
}

// ensureSeatAvailable rejects seats already occupied by another active subscription.
func (service *SubscriptionService) ensureSeatAvailable(seatID int64, ignoreSubscriptionID int64) error {
	occupant, err := service.Store.GetActiveSubscriptionBySeatID(seatID)
	if err == sql.ErrNoRows {
		frozen, frozenErr := service.Store.GetFrozenSubscriptionBySeatID(seatID, service.now())
		if frozenErr == sql.ErrNoRows {
			return nil
		}
		if frozenErr != nil {
			return frozenErr
		}
		until := ""
		if frozen.SeatFrozenUntil != nil {
			until = frozen.SeatFrozenUntil.In(cycle.Location).Format("2006-01-02 15:04")
		}
		if until == "" {
			return fmt.Errorf("该车位仍在退订冻结期内")
		}
		return fmt.Errorf("该车位冻结至 %s，暂时不能分配", until)
	}
	if err != nil {
		return err
	}
	if ignoreSubscriptionID > 0 && occupant.ID == ignoreSubscriptionID {
		return nil
	}
	return fmt.Errorf("该车位已有活跃订阅")
}

func normalizeChannels(channels []string) []string {
	seen := map[string]struct{}{}
	result := make([]string, 0, len(channels))
	for _, channel := range channels {
		channel = strings.ToLower(strings.TrimSpace(channel))
		if channel != model.ChannelGotify && channel != model.ChannelIYUU && channel != model.ChannelSMTP {
			continue
		}
		if _, exists := seen[channel]; exists {
			continue
		}
		seen[channel] = struct{}{}
		result = append(result, channel)
	}
	return result
}

// GetNotifyTemplate returns the global operator template body.
func (service *SubscriptionService) GetNotifyTemplate() (string, error) {
	return service.Store.GetSetting(model.SettingNotifyTemplate)
}

// SaveNotifyTemplate validates and stores the global operator template.
func (service *SubscriptionService) SaveNotifyTemplate(body string) error {
	body, err := validateNotifyTemplate(body)
	if err != nil {
		return err
	}
	return service.Store.SetSetting(model.SettingNotifyTemplate, body)
}

func validateNotifyTemplate(body string) (string, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", fmt.Errorf("模板不能为空")
	}
	if _, err := template.New("notify").Parse(body); err != nil {
		return "", fmt.Errorf("模板语法错误: %w", err)
	}
	return body, nil
}

// GetCustomerEmailTemplate returns the customer email template body.
func (service *SubscriptionService) GetCustomerEmailTemplate() (string, error) {
	raw, err := service.Store.GetSetting(model.SettingCustomerEmailTemplate)
	if err != nil {
		if err == sql.ErrNoRows {
			return model.DefaultCustomerEmailTemplate, nil
		}
		return "", err
	}
	if strings.TrimSpace(raw) == "" {
		return model.DefaultCustomerEmailTemplate, nil
	}
	return raw, nil
}

// SaveCustomerEmailTemplate validates and stores the customer email template.
func (service *SubscriptionService) SaveCustomerEmailTemplate(body string) error {
	body, err := validateCustomerEmailTemplate(body)
	if err != nil {
		return err
	}
	return service.Store.SetSetting(model.SettingCustomerEmailTemplate, body)
}

func validateCustomerEmailTemplate(body string) (string, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", fmt.Errorf("客户邮件模板不能为空")
	}
	if _, err := template.New("customer_email").Parse(body); err != nil {
		return "", fmt.Errorf("客户邮件模板语法错误: %w", err)
	}
	return body, nil
}

// GetPriceIncreaseCustomerEmailTemplate returns the customer email used for
// the first renewal whose bill adopts an approved higher price.
func (service *SubscriptionService) GetPriceIncreaseCustomerEmailTemplate() (string, error) {
	raw, err := service.Store.GetSetting(model.SettingPriceIncreaseCustomerEmailTemplate)
	if err != nil {
		if err == sql.ErrNoRows {
			return model.DefaultPriceIncreaseCustomerEmailTemplate, nil
		}
		return "", err
	}
	if strings.TrimSpace(raw) == "" {
		return model.DefaultPriceIncreaseCustomerEmailTemplate, nil
	}
	return raw, nil
}

// GetPriceDecreaseCustomerEmailTemplate returns the customer email used for
// the first renewal whose bill adopts an approved lower price.
func (service *SubscriptionService) GetPriceDecreaseCustomerEmailTemplate() (string, error) {
	raw, err := service.Store.GetSetting(model.SettingPriceDecreaseCustomerEmailTemplate)
	if err != nil {
		if err == sql.ErrNoRows {
			return model.DefaultPriceDecreaseCustomerEmailTemplate, nil
		}
		return "", err
	}
	if strings.TrimSpace(raw) == "" {
		return model.DefaultPriceDecreaseCustomerEmailTemplate, nil
	}
	return raw, nil
}

// SavePriceIncreaseCustomerEmailTemplate validates and stores the first
// increased-renewal email template.
func (service *SubscriptionService) SavePriceIncreaseCustomerEmailTemplate(body string) error {
	body, err := validatePriceIncreaseCustomerEmailTemplate(body)
	if err != nil {
		return err
	}
	return service.Store.SetSetting(model.SettingPriceIncreaseCustomerEmailTemplate, body)
}

// SavePriceDecreaseCustomerEmailTemplate validates and stores the lower-price
// renewal email template.
func (service *SubscriptionService) SavePriceDecreaseCustomerEmailTemplate(body string) error {
	body, err := validatePriceDecreaseCustomerEmailTemplate(body)
	if err != nil {
		return err
	}
	return service.Store.SetSetting(model.SettingPriceDecreaseCustomerEmailTemplate, body)
}

func validatePriceIncreaseCustomerEmailTemplate(body string) (string, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", fmt.Errorf("调价续费邮件模板不能为空")
	}
	if _, err := template.New("customer_price_increase").Parse(body); err != nil {
		return "", fmt.Errorf("调价续费邮件模板语法错误: %w", err)
	}
	return body, nil
}

func validatePriceDecreaseCustomerEmailTemplate(body string) (string, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", fmt.Errorf("降价续费邮件模板不能为空")
	}
	if _, err := template.New("customer_price_decrease").Parse(body); err != nil {
		return "", fmt.Errorf("降价续费邮件模板语法错误: %w", err)
	}
	return body, nil
}

// ValidateSettingsPage checks the whole settings form before the first field is
// persisted, preventing a later validation error from leaving a partial save.
func (service *SubscriptionService) ValidateSettingsPage(
	notifyTemplate string,
	customerEmailTemplate string,
	priceIncreaseCustomerEmailTemplate string,
	priceDecreaseCustomerEmailTemplate string,
	redeemPage *model.RedeemPageSettings,
	seatFreezeDays *int,
	renewalApplicationAlertEmail *string,
	businessTemplates ...BusinessEmailTemplateSettings,
) error {
	if _, err := businessEmailSettingValues(businessTemplates); err != nil {
		return err
	}
	if _, err := validateNotifyTemplate(notifyTemplate); err != nil {
		return err
	}
	if _, err := validateCustomerEmailTemplate(customerEmailTemplate); err != nil {
		return err
	}
	if _, err := validatePriceIncreaseCustomerEmailTemplate(priceIncreaseCustomerEmailTemplate); err != nil {
		return err
	}
	if _, err := validatePriceDecreaseCustomerEmailTemplate(priceDecreaseCustomerEmailTemplate); err != nil {
		return err
	}
	if redeemPage != nil {
		if _, err := normalizeRedeemPageSettings(*redeemPage); err != nil {
			return err
		}
	}
	if seatFreezeDays != nil {
		if err := validateSeatFreezeDays(*seatFreezeDays); err != nil {
			return err
		}
	}
	if renewalApplicationAlertEmail != nil {
		if _, err := normalizeRenewalApplicationAlertEmail(*renewalApplicationAlertEmail); err != nil {
			return err
		}
	}
	return nil
}

// SaveSettingsPage persists all database-backed fields from the settings page
// in one SQLite transaction. Callers should validate external file-backed
// notification configuration before invoking this method.
func (service *SubscriptionService) SaveSettingsPage(
	notifyTemplate string,
	customerEmailTemplate string,
	priceIncreaseCustomerEmailTemplate string,
	priceDecreaseCustomerEmailTemplate string,
	channels []string,
	redeemPage *model.RedeemPageSettings,
	seatFreezeDays *int,
	renewalApplicationAlertEmail *string,
	businessTemplates ...BusinessEmailTemplateSettings,
) error {
	notifyBody, err := validateNotifyTemplate(notifyTemplate)
	if err != nil {
		return err
	}
	priceDecreaseCustomerBody, err := validatePriceDecreaseCustomerEmailTemplate(
		priceDecreaseCustomerEmailTemplate,
	)
	if err != nil {
		return err
	}
	customerBody, err := validateCustomerEmailTemplate(customerEmailTemplate)
	if err != nil {
		return err
	}
	priceIncreaseCustomerBody, err := validatePriceIncreaseCustomerEmailTemplate(
		priceIncreaseCustomerEmailTemplate,
	)
	if err != nil {
		return err
	}
	encodedChannels, err := json.Marshal(normalizeChannels(channels))
	if err != nil {
		return err
	}
	values := map[string]string{
		model.SettingNotifyTemplate:                     notifyBody,
		model.SettingCustomerEmailTemplate:              customerBody,
		model.SettingPriceIncreaseCustomerEmailTemplate: priceIncreaseCustomerBody,
		model.SettingPriceDecreaseCustomerEmailTemplate: priceDecreaseCustomerBody,
		model.SettingEnabledChannels:                    string(encodedChannels),
	}
	if redeemPage != nil {
		normalized, err := normalizeRedeemPageSettings(*redeemPage)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(normalized)
		if err != nil {
			return err
		}
		values[model.SettingRedeemPageSettings] = string(encoded)
	}
	if seatFreezeDays != nil {
		if err := validateSeatFreezeDays(*seatFreezeDays); err != nil {
			return err
		}
		values[model.SettingSeatFreezeDays] = strconv.Itoa(*seatFreezeDays)
	}
	if renewalApplicationAlertEmail != nil {
		normalized, err := normalizeRenewalApplicationAlertEmail(*renewalApplicationAlertEmail)
		if err != nil {
			return err
		}
		values[model.SettingRenewalApplicationAlertEmail] = normalized
	}
	additional, err := businessEmailSettingValues(businessTemplates)
	if err != nil {
		return err
	}
	for key, value := range additional {
		values[key] = value
	}
	return service.Store.SetSettings(values)
}

func normalizeRenewalApplicationAlertEmail(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	address, err := mail.ParseAddress(raw)
	if err != nil || !strings.EqualFold(strings.TrimSpace(address.Address), raw) || len(raw) > 254 {
		return "", fmt.Errorf("申请提醒邮箱格式无效")
	}
	return strings.TrimSpace(address.Address), nil
}

// GetRenewalApplicationAlertEmail returns the optional private recipient used
// for new renewal and redemption alerts. It is never included in public settings.
func (service *SubscriptionService) GetRenewalApplicationAlertEmail() (string, error) {
	raw, err := service.Store.GetSetting(model.SettingRenewalApplicationAlertEmail)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", err
	}
	return normalizeRenewalApplicationAlertEmail(raw)
}

func validateSeatFreezeDays(days int) error {
	if days < model.MinSeatFreezeDays || days > model.MaxSeatFreezeDays {
		return fmt.Errorf(
			"退订席位冻结时间须为 %d～%d 天",
			model.MinSeatFreezeDays,
			model.MaxSeatFreezeDays,
		)
	}
	return nil
}

// GetSeatFreezeDays returns the cancellation protection window. Missing or
// blank legacy settings use the product default instead of releasing at once.
func (service *SubscriptionService) GetSeatFreezeDays() (int, error) {
	raw, err := service.Store.GetSetting(model.SettingSeatFreezeDays)
	if err != nil {
		if err == sql.ErrNoRows {
			return model.DefaultSeatFreezeDays, nil
		}
		return 0, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return model.DefaultSeatFreezeDays, nil
	}
	days, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("读取退订席位冻结时间失败: %w", err)
	}
	if err := validateSeatFreezeDays(days); err != nil {
		return 0, err
	}
	return days, nil
}

// GetEnabledChannels returns the global notify channel selection.
// Missing or blank settings fall back to defaults; an explicit empty list is preserved.
func (service *SubscriptionService) GetEnabledChannels() ([]string, error) {
	raw, err := service.Store.GetSetting(model.SettingEnabledChannels)
	if err != nil {
		if err == sql.ErrNoRows {
			return append([]string(nil), model.DefaultEnabledChannels...), nil
		}
		return nil, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return append([]string(nil), model.DefaultEnabledChannels...), nil
	}
	var channels []string
	if err := json.Unmarshal([]byte(raw), &channels); err != nil {
		return nil, fmt.Errorf("decode enabled channels: %w", err)
	}
	return normalizeChannels(channels), nil
}

// SaveEnabledChannels validates and stores the global notify channel selection.
// An empty selection is allowed (notifications will not be sent until a channel is enabled).
func (service *SubscriptionService) SaveEnabledChannels(channels []string) error {
	normalized := normalizeChannels(channels)
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	return service.Store.SetSetting(model.SettingEnabledChannels, string(encoded))
}

// GetRedeemPageSettings returns the public redemption-page copy and contact details.
func (service *SubscriptionService) GetRedeemPageSettings() (model.RedeemPageSettings, error) {
	raw, err := service.Store.GetSetting(model.SettingRedeemPageSettings)
	if err != nil {
		if err == sql.ErrNoRows {
			return model.DefaultRedeemPageSettings, nil
		}
		return model.RedeemPageSettings{}, err
	}
	if strings.TrimSpace(raw) == "" {
		return model.DefaultRedeemPageSettings, nil
	}

	// Backfill only the new promotion fields before decoding so an explicitly
	// stored false remains false without changing older settings' default rules.
	defaults := model.DefaultRedeemPageSettings
	settings := model.RedeemPageSettings{
		PromotionEnabled:  defaults.PromotionEnabled,
		PromotionBadge:    defaults.PromotionBadge,
		PromotionText:     defaults.PromotionText,
		PromotionURL:      defaults.PromotionURL,
		PromotionCTALabel: defaults.PromotionCTALabel,
	}
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return model.RedeemPageSettings{}, fmt.Errorf("decode redeem page settings: %w", err)
	}
	return redeemPageSettingsWithDefaults(settings), nil
}

// SaveRedeemPageSettings validates and stores public redemption-page settings.
func (service *SubscriptionService) SaveRedeemPageSettings(input model.RedeemPageSettings) error {
	settings, err := normalizeRedeemPageSettings(input)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return service.Store.SetSetting(model.SettingRedeemPageSettings, string(encoded))
}

func redeemPageSettingsWithDefaults(input model.RedeemPageSettings) model.RedeemPageSettings {
	defaults := model.DefaultRedeemPageSettings
	if strings.TrimSpace(input.PromotionBadge) == "" {
		input.PromotionBadge = defaults.PromotionBadge
	}
	if strings.TrimSpace(input.PromotionCTALabel) == "" {
		input.PromotionCTALabel = defaults.PromotionCTALabel
	}
	if strings.TrimSpace(input.AnnouncementTitle) == "" {
		input.AnnouncementTitle = defaults.AnnouncementTitle
	}
	if strings.TrimSpace(input.AnnouncementIntro) == "" {
		input.AnnouncementIntro = defaults.AnnouncementIntro
	}
	if len(trimNonEmptyStrings(input.AnnouncementItems)) == 0 {
		input.AnnouncementItems = append([]string(nil), defaults.AnnouncementItems...)
	} else {
		input.AnnouncementItems = upgradeLegacyRedeemAnnouncementItems(input.AnnouncementItems)
	}
	if strings.TrimSpace(input.SupportTitle) == "" {
		input.SupportTitle = defaults.SupportTitle
	}
	if strings.TrimSpace(input.SupportDescription) == "" {
		input.SupportDescription = defaults.SupportDescription
	}
	if strings.TrimSpace(input.SupportContactLabel) == "" {
		input.SupportContactLabel = defaults.SupportContactLabel
	}
	if strings.TrimSpace(input.RenewalAnnouncementTitle) == "" {
		input.RenewalAnnouncementTitle = defaults.RenewalAnnouncementTitle
	}
	if strings.TrimSpace(input.RenewalAnnouncementIntro) == "" {
		input.RenewalAnnouncementIntro = defaults.RenewalAnnouncementIntro
	}
	if len(trimNonEmptyStrings(input.RenewalAnnouncementItems)) == 0 {
		input.RenewalAnnouncementItems = append([]string(nil), defaults.RenewalAnnouncementItems...)
	} else {
		input.RenewalAnnouncementItems = upgradeLegacyRenewalAnnouncementItems(input.RenewalAnnouncementItems)
	}
	if strings.TrimSpace(input.PaymentTitle) == "" {
		input.PaymentTitle = defaults.PaymentTitle
	}
	if strings.TrimSpace(input.PaymentDescription) == "" {
		input.PaymentDescription = defaults.PaymentDescription
	}
	if input.CodexPlusWeeklyQuotaUSD <= 0 {
		input.CodexPlusWeeklyQuotaUSD = defaults.CodexPlusWeeklyQuotaUSD
	}
	if input.CodexTeamWeeklyQuotaUSD <= 0 {
		input.CodexTeamWeeklyQuotaUSD = defaults.CodexTeamWeeklyQuotaUSD
	}
	if strings.TrimSpace(input.WebPrimaryBenefitLabel) == "" {
		input.WebPrimaryBenefitLabel = defaults.WebPrimaryBenefitLabel
	}
	if strings.TrimSpace(input.WebPlusPrimaryBenefit) == "" {
		input.WebPlusPrimaryBenefit = defaults.WebPlusPrimaryBenefit
	}
	if strings.TrimSpace(input.WebTeamPrimaryBenefit) == "" {
		input.WebTeamPrimaryBenefit = defaults.WebTeamPrimaryBenefit
	}
	if strings.TrimSpace(input.WebSecondaryBenefitLabel) == "" {
		input.WebSecondaryBenefitLabel = defaults.WebSecondaryBenefitLabel
	}
	if strings.TrimSpace(input.WebPlusSecondaryBenefit) == "" {
		input.WebPlusSecondaryBenefit = defaults.WebPlusSecondaryBenefit
	}
	if strings.TrimSpace(input.WebTeamSecondaryBenefit) == "" {
		input.WebTeamSecondaryBenefit = defaults.WebTeamSecondaryBenefit
	}
	return input
}

func upgradeLegacyRedeemAnnouncementItems(items []string) []string {
	upgraded := make([]string, 0, len(items))
	for _, item := range items {
		switch strings.TrimSpace(item) {
		case "到期后若未及时续费，账号可能会被移出 Team；未备份的工作空间内容可能无法找回。",
			"到期后如果没有及时续费，席位可能会被移出空间；移出前未备份的工作空间内容可能无法找回。",
			"兑换成功后，可在本页切换到“自助续费”，也可联系客服协助续费；到期仍未续费的席位将自动移出空间。":
			upgraded = append(upgraded, model.DefaultRedeemRenewalGuidance)
		default:
			upgraded = append(upgraded, item)
		}
	}
	return upgraded
}

func upgradeLegacyRenewalAnnouncementItems(items []string) []string {
	upgraded := make([]string, 0, len(items))
	for _, item := range items {
		if strings.TrimSpace(item) == "付款金额必须与页面显示的本期应付金额完全一致，否则无法核对续费；付错金额请联系客服。" {
			upgraded = append(upgraded, model.DefaultRenewalPaymentAmountGuidance)
			continue
		}
		upgraded = append(upgraded, item)
	}
	return upgraded
}

func normalizeRedeemPageSettings(input model.RedeemPageSettings) (model.RedeemPageSettings, error) {
	input = redeemPageSettingsWithDefaults(input)

	var err error
	if input, err = normalizeRedeemPromotion(input); err != nil {
		return model.RedeemPageSettings{}, err
	}
	if input.AnnouncementTitle, err = trimRequiredLimited("兑换页公告标题", input.AnnouncementTitle, maxRedeemAnnouncementTitleLength); err != nil {
		return model.RedeemPageSettings{}, err
	}
	if input.AnnouncementIntro, err = trimRequiredLimited("兑换页公告说明", input.AnnouncementIntro, maxRedeemAnnouncementIntroLength); err != nil {
		return model.RedeemPageSettings{}, err
	}

	items := trimNonEmptyStrings(input.AnnouncementItems)
	if len(items) == 0 {
		items = append([]string(nil), model.DefaultRedeemPageSettings.AnnouncementItems...)
	}
	if len(items) > maxRedeemAnnouncementItemCount {
		return model.RedeemPageSettings{}, fmt.Errorf("兑换页公告最多 %d 条", maxRedeemAnnouncementItemCount)
	}
	for _, item := range items {
		if len([]rune(item)) > maxRedeemAnnouncementItemLength {
			return model.RedeemPageSettings{}, fmt.Errorf("兑换页公告单条最多 %d 个字", maxRedeemAnnouncementItemLength)
		}
	}
	input.AnnouncementItems = items

	if input.RenewalAnnouncementTitle, err = trimRequiredLimited("续费公告标题", input.RenewalAnnouncementTitle, maxRedeemAnnouncementTitleLength); err != nil {
		return model.RedeemPageSettings{}, err
	}
	if input.RenewalAnnouncementIntro, err = trimRequiredLimited("续费公告说明", input.RenewalAnnouncementIntro, maxRedeemAnnouncementIntroLength); err != nil {
		return model.RedeemPageSettings{}, err
	}
	renewalItems := trimNonEmptyStrings(input.RenewalAnnouncementItems)
	if len(renewalItems) == 0 {
		renewalItems = append([]string(nil), model.DefaultRedeemPageSettings.RenewalAnnouncementItems...)
	}
	if len(renewalItems) > maxRedeemAnnouncementItemCount {
		return model.RedeemPageSettings{}, fmt.Errorf("续费公告最多 %d 条", maxRedeemAnnouncementItemCount)
	}
	for _, item := range renewalItems {
		if len([]rune(item)) > maxRedeemAnnouncementItemLength {
			return model.RedeemPageSettings{}, fmt.Errorf("续费公告单条最多 %d 个字", maxRedeemAnnouncementItemLength)
		}
	}
	input.RenewalAnnouncementItems = renewalItems

	if input.SupportTitle, err = trimRequiredLimited("客服标题", input.SupportTitle, maxRedeemSupportTitleLength); err != nil {
		return model.RedeemPageSettings{}, err
	}
	if input.SupportDescription, err = trimLimited("客服说明", input.SupportDescription, maxRedeemSupportDescriptionLength); err != nil {
		return model.RedeemPageSettings{}, err
	}
	if input.SupportContactLabel, err = trimRequiredLimited("客服联系方式标签", input.SupportContactLabel, maxRedeemSupportContactLabelLength); err != nil {
		return model.RedeemPageSettings{}, err
	}
	if input.SupportWechatID, err = trimLimited("客服微信号", input.SupportWechatID, maxRedeemSupportWechatIDLength); err != nil {
		return model.RedeemPageSettings{}, err
	}
	if input.PaymentTitle, err = trimRequiredLimited("收款码标题", input.PaymentTitle, maxRedeemSupportTitleLength); err != nil {
		return model.RedeemPageSettings{}, err
	}
	if input.PaymentDescription, err = trimLimited("收款码说明", input.PaymentDescription, maxRedeemSupportDescriptionLength); err != nil {
		return model.RedeemPageSettings{}, err
	}
	if input.CodexPlusWeeklyQuotaUSD < 1 || input.CodexPlusWeeklyQuotaUSD > maxRedeemWeeklyQuotaUSD {
		return model.RedeemPageSettings{}, fmt.Errorf("Plus Codex 周额度须为 1～%d 美元", maxRedeemWeeklyQuotaUSD)
	}
	if input.CodexTeamWeeklyQuotaUSD < 1 || input.CodexTeamWeeklyQuotaUSD > maxRedeemWeeklyQuotaUSD {
		return model.RedeemPageSettings{}, fmt.Errorf("Team Codex 周额度须为 1～%d 美元", maxRedeemWeeklyQuotaUSD)
	}
	benefitFields := []struct {
		label string
		value *string
		limit int
	}{
		{label: "网页端主要权益名称", value: &input.WebPrimaryBenefitLabel, limit: maxRedeemBenefitLabelLength},
		{label: "Plus 网页端主要权益", value: &input.WebPlusPrimaryBenefit, limit: maxRedeemBenefitValueLength},
		{label: "Team 网页端主要权益", value: &input.WebTeamPrimaryBenefit, limit: maxRedeemBenefitValueLength},
		{label: "网页端附加权益名称", value: &input.WebSecondaryBenefitLabel, limit: maxRedeemBenefitLabelLength},
		{label: "Plus 网页端附加权益", value: &input.WebPlusSecondaryBenefit, limit: maxRedeemBenefitValueLength},
		{label: "Team 网页端附加权益", value: &input.WebTeamSecondaryBenefit, limit: maxRedeemBenefitValueLength},
	}
	for _, field := range benefitFields {
		*field.value, err = trimRequiredLimited(field.label, *field.value, field.limit)
		if err != nil {
			return model.RedeemPageSettings{}, err
		}
	}
	input.SupportQRCodeDataURL = strings.TrimSpace(input.SupportQRCodeDataURL)
	if input.SupportQRCodeDataURL != "" {
		if len(input.SupportQRCodeDataURL) > maxRedeemQRCodeDataURLLength {
			return model.RedeemPageSettings{}, fmt.Errorf("客服二维码图片太大，请压缩到 1MB 左右后再上传")
		}
		if !isAllowedImageDataURL(input.SupportQRCodeDataURL) {
			return model.RedeemPageSettings{}, fmt.Errorf("客服二维码仅支持 PNG、JPG 或 WebP 图片")
		}
	}
	input.PaymentQRCodeDataURL = strings.TrimSpace(input.PaymentQRCodeDataURL)
	if input.PaymentQRCodeDataURL != "" {
		if len(input.PaymentQRCodeDataURL) > maxRedeemQRCodeDataURLLength {
			return model.RedeemPageSettings{}, fmt.Errorf("续费收款码图片太大，请压缩到 1MB 左右后再上传")
		}
		if !isAllowedImageDataURL(input.PaymentQRCodeDataURL) {
			return model.RedeemPageSettings{}, fmt.Errorf("续费收款码仅支持 PNG、JPG 或 WebP 图片")
		}
	}
	return input, nil
}

func normalizeRedeemPromotion(input model.RedeemPageSettings) (model.RedeemPageSettings, error) {
	fields := []struct {
		label string
		value *string
		limit int
	}{
		{"推广标记", &input.PromotionBadge, maxRedeemPromotionBadgeLength},
		{"推广文案", &input.PromotionText, maxRedeemPromotionTextLength},
		{"推广按钮文字", &input.PromotionCTALabel, maxRedeemPromotionCTALabelLength},
	}
	for _, field := range fields {
		value, err := trimLimited(field.label, *field.value, field.limit)
		if err != nil {
			return model.RedeemPageSettings{}, err
		}
		if strings.ContainsAny(value, "<>") {
			return model.RedeemPageSettings{}, fmt.Errorf("%s仅支持纯文本，不能包含 HTML 标签或尖括号", field.label)
		}
		*field.value = value
	}
	input.PromotionURL = strings.TrimSpace(input.PromotionURL)
	if input.PromotionEnabled {
		if input.PromotionText == "" {
			return model.RedeemPageSettings{}, fmt.Errorf("启用推广时请填写推广文案")
		}
		if input.PromotionURL == "" {
			return model.RedeemPageSettings{}, fmt.Errorf("启用推广时请填写推广链接")
		}
	}
	if input.PromotionURL != "" {
		if err := validateRedeemPromotionURL(input.PromotionURL); err != nil {
			return model.RedeemPageSettings{}, err
		}
	}
	return input, nil
}

func validateRedeemPromotionURL(value string) error {
	if len(value) > maxRedeemPromotionURLLength {
		return fmt.Errorf("推广链接最多 %d 字节", maxRedeemPromotionURLLength)
	}
	invalid := func() error {
		return fmt.Errorf("推广链接须为完整的 HTTP 或 HTTPS 地址，不能包含账号密码、反斜杠、空白、控制字符或无效的主机及端口")
	}
	if strings.ContainsAny(value, "\\<>") || strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return invalid()
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Opaque != "" || parsed.User != nil || parsed.Host == "" {
		return invalid()
	}
	// Parse validates path escapes but leaves RawQuery untouched. Keep API
	// saves consistent with the browser's promotion URL validation.
	if _, err := url.QueryUnescape(parsed.RawQuery); err != nil {
		return invalid()
	}
	host := parsed.Hostname()
	if host == "" || strings.HasSuffix(parsed.Host, ":") {
		return invalid()
	}
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return invalid()
		}
	}
	if strings.HasPrefix(parsed.Host, "[") || strings.Contains(host, ":") {
		if !strings.HasPrefix(parsed.Host, "[") || net.ParseIP(host) == nil {
			return invalid()
		}
	} else {
		if strings.ContainsAny(host, "[]") || len(host) > 253 {
			return invalid()
		}
		for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
			if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
				return invalid()
			}
			for _, r := range label {
				if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' {
					return invalid()
				}
			}
		}
	}
	return nil
}

func trimNonEmptyStrings(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			result = append(result, value)
		}
	}
	return result
}

func isAllowedImageDataURL(value string) bool {
	return strings.HasPrefix(value, "data:image/png;base64,") ||
		strings.HasPrefix(value, "data:image/jpeg;base64,") ||
		strings.HasPrefix(value, "data:image/jpg;base64,") ||
		strings.HasPrefix(value, "data:image/webp;base64,")
}

// RenderMessage renders the operator notify template for a subscription.
func (service *SubscriptionService) RenderMessage(subscription model.Subscription) (string, error) {
	templateBody, err := service.GetNotifyTemplate()
	if err != nil {
		return "", err
	}
	dueAt, err := service.nextDueForTemplate(subscription)
	if err != nil {
		return "", err
	}
	return service.renderTemplateForDueDate("notify", templateBody, subscription, dueAt)
}

// RenderCustomerEmail renders the customer email template for a subscription.
func (service *SubscriptionService) RenderCustomerEmail(subscription model.Subscription) (string, error) {
	_, message, err := service.manualCustomerEmailContent(subscription)
	return message, err
}

func (service *SubscriptionService) renderMessageForDueDate(subscription model.Subscription, dueAt time.Time) (string, error) {
	templateBody, err := service.GetNotifyTemplate()
	if err != nil {
		return "", err
	}
	return service.renderTemplateForDueDate("notify", templateBody, subscription, dueAt)
}

func (service *SubscriptionService) renderCustomerEmailForDueDate(subscription model.Subscription, dueAt time.Time) (string, error) {
	var templateBody string
	var err error
	dueDate := cycle.FormatDate(dueAt)
	switch {
	case priceIncreaseAppliesForDueDate(subscription, dueDate):
		templateBody, err = service.GetPriceIncreaseCustomerEmailTemplate()
	case priceDecreaseAppliesForDueDate(subscription, dueDate):
		templateBody, err = service.GetPriceDecreaseCustomerEmailTemplate()
	default:
		templateBody, err = service.GetCustomerEmailTemplate()
	}
	if err != nil {
		return "", err
	}
	return service.renderTemplateForDueDate("customer_email", templateBody, subscription, dueAt)
}

func (service *SubscriptionService) renderPriceIncreaseAdvanceNoticeForDueDate(
	subscription model.Subscription,
	dueAt time.Time,
) (string, error) {
	dueDate := cycle.FormatDate(dueAt)
	if !priceChangeAppliesForDueDate(subscription, dueDate) {
		return "", fmt.Errorf("scheduled price change no longer applies")
	}
	templateBody, err := service.priceChangeCustomerEmailTemplate(subscription, dueDate)
	if err != nil {
		return "", err
	}
	return service.renderTemplateForDueDate(
		"price_increase_advance_notice",
		templateBody,
		subscription,
		dueAt,
	)
}

func (service *SubscriptionService) priceChangeCustomerEmailTemplate(
	subscription model.Subscription,
	dueDate string,
) (string, error) {
	if priceDecreaseAppliesForDueDate(subscription, dueDate) {
		return service.GetPriceDecreaseCustomerEmailTemplate()
	}
	return service.GetPriceIncreaseCustomerEmailTemplate()
}

func parseTemplateDueDate(value string) (time.Time, error) {
	dueAt, err := time.ParseInLocation("2006-01-02", value, cycle.Location)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid due date %q", value)
	}
	return dueAt, nil
}

func (service *SubscriptionService) nextDueForTemplate(subscription model.Subscription) (time.Time, error) {
	if isOneMonthRental(subscription) {
		_, periodEnd, err := oneMonthRentalPeriod(subscription)
		return periodEnd, err
	}
	schedule, err := subscription.BillingSchedule()
	if err != nil {
		return time.Time{}, err
	}
	return schedule.NextDue(service.now()), nil
}

// manualCustomerEmailDueDate gives a due or overdue payment priority over a
// future price change. An upcoming reminder can still announce an arranged price.
func (service *SubscriptionService) manualCustomerEmailDueDate(subscription model.Subscription) (time.Time, error) {
	if isPlusSubscription(subscription) {
		return service.nextDueForTemplate(subscription)
	}
	schedule, err := subscription.BillingSchedule()
	if err != nil {
		return time.Time{}, err
	}
	paidDueDates, err := service.Store.ListPaidDueDatesForSubscription(subscription.ID)
	if err != nil {
		return time.Time{}, err
	}
	now := service.now()
	dueAt, err := schedule.FirstUnpaid(now, paidDueDates, subscription.DueExtensionUnpaidBaseDate)
	if err != nil {
		return time.Time{}, err
	}
	if cycle.DaysRemaining(dueAt, now) <= 0 {
		return dueAt, nil
	}
	if subscription.NextPriceCents != nil {
		effectiveDueDate := strings.TrimSpace(subscription.NextPriceEffectiveDueDate)
		if effectiveDueDate != "" {
			return parseTemplateDueDate(effectiveDueDate)
		}
	}
	return dueAt, nil
}

// manualCustomerEmailContent is the single source of truth shared by preview
// and actual SMTP delivery. Keeping both paths together prevents the operator
// from confirming one template while a different template is sent.
func (service *SubscriptionService) manualCustomerEmailContent(
	subscription model.Subscription,
) (subject string, message string, err error) {
	dueAt, err := service.manualCustomerEmailDueDate(subscription)
	if err != nil {
		return "", "", err
	}
	message, err = service.renderCustomerEmailForDueDate(subscription, dueAt)
	if err != nil {
		return "", "", err
	}
	return customerEmailSubjectForDueDate(subscription, dueAt), message, nil
}

func (service *SubscriptionService) renderTemplateForDueDate(
	name string,
	templateBody string,
	subscription model.Subscription,
	dueAt time.Time,
) (string, error) {
	parsed, err := template.New(name).Parse(templateBody)
	if err != nil {
		return "", err
	}
	daysUntilDue := cycle.DaysRemaining(dueAt, service.now())
	amountDueCents := billAmountCentsForDueDate(subscription, cycle.FormatDate(dueAt))
	data := model.TemplateData{
		Name:             templateDisplayName(subscription),
		SubscriptionName: subscription.Name,
		CustomerEmail:    subscription.CustomerEmail,
		CustomerWechat:   subscription.CustomerWechat,
		AccountName:      displayAccountName(subscription),
		SeatName:         subscription.SeatName,
		PricePerPerson:   cycle.FormatCents(amountDueCents),
		PreviousPrice:    cycle.FormatCents(subscription.PricePerPersonCents),
		AmountDue:        cycle.FormatCents(amountDueCents),
		CycleDesc:        cycle.DescribeCron(subscription.CronExpr),
		NextDueDate:      cycle.FormatDate(dueAt),
		DaysUntilDue:     daysUntilDue,
		DueInText:        dueInText(daysUntilDue),
		Remark:           subscription.Remark,
		TradeURL:         subscription.TradeURL,
	}
	var buffer bytes.Buffer
	if err := parsed.Execute(&buffer, data); err != nil {
		return "", err
	}
	return strings.TrimSpace(buffer.String()), nil
}

func dueInText(days int) string {
	switch {
	case days > 0:
		return fmt.Sprintf("还有 %d 天到期", days)
	case days == 0:
		return "今天到期"
	default:
		return fmt.Sprintf("已过期 %d 天", -days)
	}
}

// PreviewTemplate renders an arbitrary (possibly unsaved) template body with live
// sample data: the first active subscription, or synthetic values when none exist.
func (service *SubscriptionService) PreviewTemplate(name string, templateBody string) (rendered string, sampleName string, err error) {
	if IsBusinessEmailTemplateKind(name) {
		data := sampleBusinessEmailData(name, "customer@example.com", cycle.FormatDateTime(service.now()))
		rendered, err = renderBusinessEmailTemplate(templateBody, data)
		if err != nil {
			return "", "", err
		}
		return "【虚拟示例，仅用于模板预览】\n\n" + rendered, "虚拟示例 · customer@example.com", nil
	}
	subscription, err := service.sampleSubscription()
	if err != nil {
		return "", "", err
	}
	dueAt, err := service.nextDueForTemplate(subscription)
	if err != nil {
		return "", "", err
	}
	if name == "customer_price_increase" || name == "customer_price_decrease" {
		previewPrice := subscription.PricePerPersonCents + 1000
		if name == "customer_price_decrease" {
			previewPrice = maxInt64(100, subscription.PricePerPersonCents-1000)
		}
		subscription.NextPriceCents = &previewPrice
		subscription.NextPriceEffectiveDueDate = cycle.FormatDate(dueAt)
	}
	rendered, err = service.renderTemplateForDueDate(name, templateBody, subscription, dueAt)
	if err != nil {
		return "", "", err
	}
	return rendered, templateDisplayName(subscription), nil
}

func (service *SubscriptionService) sampleSubscription() (model.Subscription, error) {
	subscriptions, err := service.Store.ListSubscriptions()
	if err != nil {
		return model.Subscription{}, err
	}
	if len(subscriptions) > 0 {
		return subscriptions[0], nil
	}
	return model.Subscription{
		Name:                "示例订阅",
		PricePerPersonCents: 2000,
		CronExpr:            "interval:30d",
		BoardedAt:           cycle.FormatDate(service.now()),
		CustomerEmail:       "customer@example.com",
		AccountName:         "owner@example.com",
		SeatName:            "seat1",
		Remark:              "示例备注",
		TradeURL:            "https://example.com/order/123",
	}, nil
}

func templateDisplayName(subscription model.Subscription) string {
	if customerEmail := strings.TrimSpace(subscription.CustomerEmail); customerEmail != "" {
		return customerEmail
	}
	if name := strings.TrimSpace(subscription.Name); name != "" {
		return name
	}
	return displayAccountName(subscription)
}

// SendCustomerEmail sends the customer template to the subscription's customer email.
func (service *SubscriptionService) SendCustomerEmail(ctx context.Context, subscriptionID int64) error {
	service.dueNotificationMu.Lock()
	defer service.dueNotificationMu.Unlock()
	subscription, err := service.Store.GetSubscriptionIncludingArchived(subscriptionID)
	if err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("订阅不存在")
		}
		return err
	}
	if subscription.RenewalDeferredAt != nil {
		return fmt.Errorf("客户续费已搁置，请先恢复跟进")
	}
	if isPlusSubscription(subscription) {
		return fmt.Errorf("Plus 出租仅使用微信人工续费，不发送客户邮件")
	}
	if strings.TrimSpace(subscription.CustomerEmail) == "" {
		return fmt.Errorf("该订阅未填写客户邮箱")
	}
	if err := service.ensureNoPendingAfterSales(subscriptionID, "发送提醒"); err != nil {
		return err
	}
	configuration, registry := service.runtimeConfigSnapshot()
	if !configuration.SMTPConfigured() {
		return fmt.Errorf("SMTP 未配置（需 host/port/from/username/password）")
	}
	title, message, err := service.manualCustomerEmailContent(subscription)
	if err != nil {
		return err
	}
	sender, ok := registry.Get(model.ChannelSMTP)
	if !ok {
		return fmt.Errorf("SMTP 发送器未就绪，请保存通知配置后重试")
	}
	if err := sendCustomerSMTP(ctx, sender, subscription.CustomerEmail, title, message); err != nil {
		return err
	}
	// Record recovery as a separate outcome so scheduled failures remain intact
	// for audit and dashboard metrics. Delivery has already succeeded, so do not
	// return a persistence error that could make the operator resend by mistake.
	if err := service.Store.RecordManualCustomerEmailSuccess(subscriptionID); err != nil {
		log.Printf("record manual customer email success for subscription %d: %v", subscriptionID, err)
	}
	return nil
}

// SendTestCustomerEmail sends one deliverability test using the same stored
// template, HTML renderer and SMTP route as a real customer reminder. Synthetic
// subscription data prevents real customer details from leaking into the test.
func (service *SubscriptionService) SendTestCustomerEmail(
	ctx context.Context,
	recipient string,
	templateKind string,
) error {
	recipient, err := normalizeCustomerEmail(recipient)
	if err != nil || recipient == "" || len(recipient) > 254 {
		return fmt.Errorf("测试邮箱格式无效")
	}

	if IsBusinessEmailTemplateKind(templateKind) {
		return service.sendTestBusinessEmail(ctx, recipient, templateKind)
	}

	var templateBody string
	var subjectPrefix string
	priceChange := ""
	switch templateKind {
	case "customer":
		templateBody, err = service.GetCustomerEmailTemplate()
		subjectPrefix = "[测试] 拼车续费提醒 · "
	case "customer_price_increase":
		templateBody, err = service.GetPriceIncreaseCustomerEmailTemplate()
		subjectPrefix = "[测试] 拼车续费价格调整通知 · "
		priceChange = "increase"
	case "customer_price_decrease":
		templateBody, err = service.GetPriceDecreaseCustomerEmailTemplate()
		subjectPrefix = "[测试] 拼车续费优惠通知 · "
		priceChange = "decrease"
	default:
		return fmt.Errorf("无效的客户邮件模板类型")
	}
	if err != nil {
		return err
	}

	dueAt := cycle.StartOfDay(service.now()).AddDate(0, 0, 7)
	subscription := model.Subscription{
		Name:                "邮件测试订阅",
		PricePerPersonCents: 8800,
		CronExpr:            "interval:30d",
		BoardedAt:           cycle.FormatDate(service.now()),
		CustomerEmail:       recipient,
		CustomerWechat:      "test-contact",
		AccountName:         "team-owner@example.com",
		SeatName:            "车位 1",
		Remark:              "邮件送达测试",
	}
	if priceChange != "" {
		nextPrice := int64(9800)
		if priceChange == "decrease" {
			nextPrice = int64(7800)
		}
		subscription.NextPriceCents = &nextPrice
		subscription.NextPriceEffectiveDueDate = cycle.FormatDate(dueAt)
	}
	message, err := service.renderTemplateForDueDate(
		"customer_email_test",
		templateBody,
		subscription,
		dueAt,
	)
	if err != nil {
		return err
	}

	configuration, registry := service.runtimeConfigSnapshot()
	if !configuration.SMTPConfigured() {
		return fmt.Errorf("SMTP 未配置（需 host/port/from/username/password）")
	}
	sender, ok := registry.Get(model.ChannelSMTP)
	if !ok {
		return fmt.Errorf("SMTP 发送器未就绪，请保存通知配置后重试")
	}
	return sendCustomerSMTP(
		ctx,
		sender,
		recipient,
		subjectPrefix+recipient,
		message,
	)
}

func customerEmailSubject(subscription model.Subscription) string {
	return "拼车续费提醒 · " + templateDisplayName(subscription)
}

func customerEmailSubjectForDueDate(subscription model.Subscription, dueAt time.Time) string {
	if priceChangeAppliesForDueDate(subscription, cycle.FormatDate(dueAt)) {
		return "拼车续费价格调整通知 · " + templateDisplayName(subscription)
	}
	return customerEmailSubject(subscription)
}

func customerEmailSubjectForNotification(
	subscription model.Subscription,
	dueAt time.Time,
	kind string,
) string {
	if kind == model.NotificationKindPriceIncreaseNotice &&
		priceChangeAppliesForDueDate(subscription, cycle.FormatDate(dueAt)) {
		return "拼车续费价格调整提前告知 · " + templateDisplayName(subscription)
	}
	return customerEmailSubjectForDueDate(subscription, dueAt)
}

// Export builds a JSON-serializable export payload.
func (service *SubscriptionService) Export() (model.ExportPayload, error) {
	subscriptions, err := service.Store.ListSubscriptions()
	if err != nil {
		return model.ExportPayload{}, err
	}
	templateBody, err := service.GetNotifyTemplate()
	if err != nil {
		return model.ExportPayload{}, err
	}
	customerTemplateBody, err := service.GetCustomerEmailTemplate()
	if err != nil {
		return model.ExportPayload{}, err
	}
	priceIncreaseCustomerTemplateBody, err := service.GetPriceIncreaseCustomerEmailTemplate()
	if err != nil {
		return model.ExportPayload{}, err
	}
	priceDecreaseCustomerTemplateBody, err := service.GetPriceDecreaseCustomerEmailTemplate()
	if err != nil {
		return model.ExportPayload{}, err
	}
	renewalSuccessTemplate, err := service.GetRenewalSuccessCustomerEmailTemplate()
	if err != nil {
		return model.ExportPayload{}, err
	}
	benefitTemplate, err := service.GetCustomerBenefitEmailTemplate()
	if err != nil {
		return model.ExportPayload{}, err
	}
	enabledChannels, err := service.GetEnabledChannels()
	if err != nil {
		return model.ExportPayload{}, err
	}
	redeemPageSettings, err := service.GetRedeemPageSettings()
	if err != nil {
		return model.ExportPayload{}, err
	}
	seatFreezeDays, err := service.GetSeatFreezeDays()
	if err != nil {
		return model.ExportPayload{}, err
	}
	renewalApplicationAlertEmail, err := service.GetRenewalApplicationAlertEmail()
	if err != nil {
		return model.ExportPayload{}, err
	}
	accounts, err := service.Store.ListAccounts()
	if err != nil {
		return model.ExportPayload{}, err
	}
	benefits, err := service.Store.ListCustomerBenefits()
	if err != nil {
		return model.ExportPayload{}, err
	}
	operatingExpenses, err := service.Store.ListOperatingExpenses()
	if err != nil {
		return model.ExportPayload{}, err
	}

	exportAccounts := make([]model.ExportAccount, 0, len(accounts))
	for _, account := range accounts {
		seats, seatErr := service.Store.ListSeatsByAccount(account.ID)
		if seatErr != nil {
			return model.ExportPayload{}, seatErr
		}
		exportSeats := make([]model.ExportSeat, 0, len(seats))
		for _, seat := range seats {
			exportSeats = append(exportSeats, model.ExportSeat{
				ID:   seat.ID,
				Name: seat.Name,
			})
		}
		exportAccounts = append(exportAccounts, model.ExportAccount{
			ID:                   account.ID,
			Name:                 account.Name,
			Remark:               account.Remark,
			PaymentMethod:        account.PaymentMethod,
			Email:                account.Email,
			SpaceName:            account.SpaceName,
			OpenedAt:             account.OpenedAt,
			CostCents:            account.CostCents,
			CostYuan:             cycle.FormatCents(account.CostCents),
			TotalCostCents:       account.TotalCostCents,
			TotalCostYuan:        cycle.FormatCents(account.TotalCostCents),
			ZeroRenewalNextMonth: account.ZeroRenewalNextMonth,
			Seats:                exportSeats,
		})
	}

	payload := model.ExportPayload{
		RenewalSuccessCustomerEmailTemplate: renewalSuccessTemplate,
		CustomerBenefitEmailTemplate:        benefitTemplate,
		ExportedAt:                          cycle.Now().Format(time.RFC3339),
		NotifyTemplate:                      templateBody,
		CustomerEmailTemplate:               customerTemplateBody,
		PriceIncreaseCustomerEmailTemplate:  priceIncreaseCustomerTemplateBody,
		PriceDecreaseCustomerEmailTemplate:  priceDecreaseCustomerTemplateBody,
		EnabledChannels:                     enabledChannels,
		RedeemPageSettings:                  redeemPageSettings,
		SeatFreezeDays:                      seatFreezeDays,
		RenewalApplicationAlertEmail:        renewalApplicationAlertEmail,
		Accounts:                            exportAccounts,
		Subscriptions:                       make([]model.ExportSubscription, 0, len(subscriptions)),
		CustomerBenefits:                    benefits,
		OperatingExpenses:                   operatingExpenses,
	}
	payload.SubscriptionDueExtensions, err = service.Store.ListSubscriptionDueExtensions()
	if err != nil {
		return model.ExportPayload{}, err
	}
	payload.SubscriptionDueExtensionRevisions, err = service.Store.ListSubscriptionDueExtensionRevisions()
	if err != nil {
		return model.ExportPayload{}, err
	}
	for _, subscription := range subscriptions {
		profitCents := countedProfitCents(subscription)
		accountName := displayAccountName(subscription)
		nextPriceYuan := ""
		if subscription.NextPriceCents != nil {
			nextPriceYuan = cycle.FormatCents(*subscription.NextPriceCents)
		}
		payload.Subscriptions = append(payload.Subscriptions, model.ExportSubscription{
			ID:                        subscription.ID,
			Name:                      subscription.Name,
			BusinessType:              subscription.BusinessType,
			PricePerPersonCents:       subscription.PricePerPersonCents,
			PricePerPersonYuan:        cycle.FormatCents(subscription.PricePerPersonCents),
			NextPriceCents:            subscription.NextPriceCents,
			NextPriceYuan:             nextPriceYuan,
			NextPriceEffectiveDueDate: subscription.NextPriceEffectiveDueDate,
			CostCents:                 subscription.CostCents,
			CostYuan:                  cycle.FormatCents(subscription.CostCents),
			IsResale:                  subscription.IsResale,
			AgencyFeeCents:            subscription.AgencyFeeCents,
			AgencyFeeYuan:             cycle.FormatCents(subscription.AgencyFeeCents),
			ProfitCents:               profitCents,
			ProfitYuan:                cycle.FormatCents(profitCents),
			CronExpr:                  subscription.CronExpr,
			NotifyOffsets:             subscription.NotifyOffsets,
			// Legacy per-subscription field; prefer EnabledChannels on the payload root.
			Channels:         subscription.Channels,
			Remark:           subscription.Remark,
			TradeURL:         subscription.TradeURL,
			CustomerEmail:    subscription.CustomerEmail,
			CustomerWechat:   subscription.CustomerWechat,
			SeatID:           subscription.SeatID,
			SeatName:         subscription.SeatName,
			AccountID:        subscription.AccountID,
			AccountName:      accountName,
			SubscriptionType: accountName,
			CreatedAt:        subscription.CreatedAt.UTC().Format(time.RFC3339),
			UpdatedAt:        subscription.UpdatedAt.UTC().Format(time.RFC3339),
		})
	}
	return payload, nil
}

// TestNotify immediately sends to globally enabled channels.
func (service *SubscriptionService) TestNotify(ctx context.Context, subscriptionID int64) error {
	subscription, err := service.Store.GetSubscription(subscriptionID)
	if err != nil {
		return err
	}
	if err := service.ensureNoPendingAfterSales(subscriptionID, "发送通知"); err != nil {
		return err
	}
	message, err := service.RenderMessage(subscription)
	if err != nil {
		return err
	}
	return service.sendToEnabledChannels(ctx, "拼车收钱（测试）", message, subscriptionID)
}

// TestEnabledChannels sends a fixed test message to globally enabled channels.
func (service *SubscriptionService) TestEnabledChannels(ctx context.Context) error {
	message := "这是一条拼车通知渠道测试消息。若收到本条，说明当前启用渠道可用。"
	return service.sendToEnabledChannels(ctx, "拼车通知渠道测试", message, 0)
}

// PreviewCustomerEmail returns the filled customer-email template for confirmation UI.
func (service *SubscriptionService) PreviewCustomerEmail(subscriptionID int64) (to string, subject string, body string, err error) {
	subscription, err := service.Store.GetSubscriptionIncludingArchived(subscriptionID)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", "", "", fmt.Errorf("订阅不存在")
		}
		return "", "", "", err
	}
	if isPlusSubscription(subscription) {
		return "", "", "", fmt.Errorf("Plus 出租仅使用微信人工续费，不发送客户邮件")
	}
	if strings.TrimSpace(subscription.CustomerEmail) == "" {
		return "", "", "", fmt.Errorf("该订阅未填写客户邮箱")
	}
	subject, body, err = service.manualCustomerEmailContent(subscription)
	if err != nil {
		return "", "", "", err
	}
	return subscription.CustomerEmail, subject, body, nil
}

func (service *SubscriptionService) sendToEnabledChannels(ctx context.Context, title string, message string, subscriptionID int64) error {
	enabledChannels, err := service.GetEnabledChannels()
	if err != nil {
		return err
	}
	if len(enabledChannels) == 0 {
		return fmt.Errorf("请先在设置中启用至少一个通知渠道")
	}

	_, registry := service.runtimeConfigSnapshot()
	var failures []error
	for _, channel := range enabledChannels {
		sender, ok := registry.Get(channel)
		if !ok {
			failures = append(failures, fmt.Errorf("%s: not configured", channel))
			if subscriptionID > 0 {
				if err := service.Store.InsertTestNotificationLog(subscriptionID, channel, model.NotificationStatusFailed, "channel not configured"); err != nil {
					failures = append(failures, fmt.Errorf("persist %s test notification result: %w", channel, err))
				}
			}
			continue
		}
		if err := sender.Send(ctx, title, message); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", channel, err))
			if subscriptionID > 0 {
				if logErr := service.Store.InsertTestNotificationLog(subscriptionID, channel, model.NotificationStatusFailed, err.Error()); logErr != nil {
					failures = append(failures, fmt.Errorf("persist %s test notification result: %w", channel, logErr))
				}
			}
			continue
		}
		if subscriptionID > 0 {
			if err := service.Store.InsertTestNotificationLog(subscriptionID, channel, model.NotificationStatusSuccess, ""); err != nil {
				failures = append(failures, fmt.Errorf("persist %s test notification result: %w", channel, err))
			}
		}
	}
	return errors.Join(failures...)
}

// ProcessDueNotifications plans and sends due scheduled notifications.
// Positive offsets email customers via SMTP; due-day unpaid items notify the operator via IYUU.
func (service *SubscriptionService) ProcessDueNotifications(ctx context.Context) error {
	service.dueNotificationMu.Lock()
	defer service.dueNotificationMu.Unlock()

	if _, err := service.Store.RestoreExpiredCancellationRequests(service.now()); err != nil {
		return err
	}
	subscriptions, err := service.Store.ListSubscriptions()
	if err != nil {
		return err
	}
	now := service.now()
	today := cycle.FormatDate(now)

	for _, subscription := range subscriptions {
		if subscription.RenewalDeferredAt != nil {
			continue
		}
		pendingCount, err := service.Store.CountPendingAfterSalesCasesBySubscription(subscription.ID)
		if err != nil {
			return err
		}
		if pendingCount > 0 {
			continue
		}
		if err := service.planSubscription(ctx, subscription, now, today); err != nil {
			return err
		}
	}

	pendingLogs, err := service.Store.ListRetryableNotifications(now)
	if err != nil {
		return err
	}

	type digestGroup struct {
		channel string
		date    string
		logs    []model.NotificationLog
	}
	groups := make([]*digestGroup, 0)
	groupIndex := map[string]int{}
	var failures []error

	for _, logEntry := range pendingLogs {
		if notificationWindowExpired(logEntry, today) {
			failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationCanceled(logEntry.ID)))
			continue
		}
		if !notificationSendDateMatches(logEntry, now, today) {
			continue
		}
		expectedChannel, ok := scheduledChannelForOffset(logEntry.OffsetDays)
		if !ok || logEntry.Channel != expectedChannel {
			failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationFailure(
				logEntry.ID,
				logEntry.AttemptCount,
				"scheduled channel no longer used",
				nil,
				true,
			)))
			continue
		}
		key := logEntry.Channel + "|" + cycle.FormatDate(now)
		index, ok := groupIndex[key]
		if !ok {
			index = len(groups)
			groupIndex[key] = index
			groups = append(groups, &digestGroup{
				channel: logEntry.Channel,
				date:    cycle.FormatDate(now),
				logs:    nil,
			})
		}
		groups[index].logs = append(groups[index].logs, logEntry)
	}

	for _, group := range groups {
		if err := service.attemptScheduledSend(ctx, group.channel, group.logs); err != nil {
			failures = append(failures, fmt.Errorf("scheduled %s notifications: %w", group.channel, err))
		}
	}
	return errors.Join(failures...)
}

func (service *SubscriptionService) planSubscription(
	ctx context.Context,
	subscription model.Subscription,
	now time.Time,
	today string,
) error {
	_ = ctx
	schedule, err := subscription.BillingSchedule()
	if err != nil {
		return nil
	}
	// The effective period can be several occurrences beyond the immediate next
	// due date (notably for weekly subscriptions). Plan from the persisted
	// effective date itself so the 30-day notice is not discovered too late.
	if subscription.NextPriceCents != nil &&
		*subscription.NextPriceCents != subscription.PricePerPersonCents &&
		strings.TrimSpace(subscription.NextPriceEffectiveDueDate) != "" {
		effectiveAt, parseErr := time.ParseInLocation(
			"2006-01-02",
			strings.TrimSpace(subscription.NextPriceEffectiveDueDate),
			cycle.Location,
		)
		if parseErr == nil {
			if err := service.planPriceIncreaseAdvanceNotice(subscription.ID, effectiveAt, now); err != nil {
				return err
			}
		}
	}

	candidates := make([]time.Time, 0, 2)
	if isOneMonthRental(subscription) {
		_, periodEnd, periodErr := oneMonthRentalPeriod(subscription)
		if periodErr != nil {
			return nil
		}
		candidates = append(candidates, periodEnd)
	} else {
		if lastDue, found := schedule.LastDue(now); found {
			candidates = append(candidates, lastDue)
		}
		nextDue := schedule.NextDue(now)
		candidates = append(candidates, nextDue)
	}

	for _, dueAt := range candidates {
		dueDate := cycle.FormatDate(dueAt)
		paid, err := service.Store.IsDuePaid(subscription.ID, dueDate)
		if err != nil {
			return err
		}
		if paid {
			continue
		}
		if err := service.planScheduledNotification(subscription.ID, dueAt, now, today, 0, model.ChannelIYUU); err != nil {
			return err
		}
		if isPlusSubscription(subscription) {
			continue
		}
		for _, offsetDays := range subscription.NotifyOffsets {
			if offsetDays <= 0 {
				continue
			}
			sendAt := cycle.SendAt(dueAt, offsetDays)
			if sendAt.After(now) || cycle.FormatDate(sendAt) != today {
				continue
			}
			if err := service.planScheduledNotification(subscription.ID, dueAt, now, today, offsetDays, model.ChannelSMTP); err != nil {
				return err
			}
		}
	}
	return nil
}

func (service *SubscriptionService) planPriceIncreaseAdvanceNotice(
	subscriptionID int64,
	dueAt time.Time,
	now time.Time,
) error {
	// Very late changes rely on the normal renewal reminder to avoid sending two
	// near-identical emails a few days apart. Earlier changes receive an advance
	// notice, sent immediately when the ideal 30-day send date has already passed.
	if cycle.DaysRemaining(dueAt, now) < 14 {
		return nil
	}
	sendAt := cycle.SendAt(dueAt, minimumPriceIncreaseNoticeDays)
	if sendAt.After(now) {
		return nil
	}
	_, err := service.Store.UpsertPendingNotification(
		subscriptionID,
		cycle.FormatDate(dueAt),
		minimumPriceIncreaseNoticeDays,
		model.ChannelSMTP,
		model.NotificationKindPriceIncreaseNotice,
	)
	return err
}

func (service *SubscriptionService) planScheduledNotification(
	subscriptionID int64,
	dueAt time.Time,
	now time.Time,
	today string,
	offsetDays int,
	channel string,
) error {
	sendAt := cycle.SendAt(dueAt, offsetDays)
	if sendAt.After(now) || cycle.FormatDate(sendAt) != today {
		return nil
	}
	logEntry, err := service.Store.UpsertPendingNotification(
		subscriptionID,
		cycle.FormatDate(dueAt),
		offsetDays,
		channel,
		model.NotificationKindScheduled,
	)
	if err != nil {
		return err
	}
	if logEntry.Status == model.NotificationStatusSuccess {
		return nil
	}
	if logEntry.Status == model.NotificationStatusFailed {
		return nil
	}
	return nil
}

func scheduledChannelForOffset(offsetDays int) (string, bool) {
	if offsetDays == 0 {
		return model.ChannelIYUU, true
	}
	if offsetDays > 0 {
		return model.ChannelSMTP, true
	}
	return "", false
}

func notificationSendDateMatches(logEntry model.NotificationLog, now time.Time, today string) bool {
	dueAt, err := time.ParseInLocation("2006-01-02", logEntry.DueDate, cycle.Location)
	if err != nil {
		return false
	}
	sendAt := cycle.SendAt(dueAt, logEntry.OffsetDays)
	if logEntry.Kind == model.NotificationKindPriceIncreaseNotice {
		return !sendAt.After(now) && today < cycle.FormatDate(dueAt)
	}
	return !sendAt.After(now) && cycle.FormatDate(sendAt) == today
}

func notificationWindowExpired(logEntry model.NotificationLog, today string) bool {
	dueAt, err := time.ParseInLocation("2006-01-02", logEntry.DueDate, cycle.Location)
	if err != nil {
		return true
	}
	if logEntry.Kind == model.NotificationKindPriceIncreaseNotice {
		return today >= cycle.FormatDate(dueAt)
	}
	return cycle.FormatDate(cycle.SendAt(dueAt, logEntry.OffsetDays)) < today
}

func (service *SubscriptionService) attemptScheduledSend(ctx context.Context, channel string, logEntries []model.NotificationLog) error {
	if channel == model.ChannelSMTP {
		return service.attemptCustomerEmailSends(ctx, logEntries)
	}
	return service.attemptDigestSend(ctx, channel, logEntries)
}

func (service *SubscriptionService) attemptCustomerEmailSends(ctx context.Context, logEntries []model.NotificationLog) error {
	_, registry := service.runtimeConfigSnapshot()
	sender, ok := registry.Get(model.ChannelSMTP)

	var failures []error
	for _, logEntry := range logEntries {
		current, err := service.Store.GetNotificationLogByID(logEntry.ID)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		logEntry = current
		if logEntry.Status != model.NotificationStatusPending {
			continue
		}
		if logEntry.AttemptCount >= maxAttempts {
			failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationFailure(logEntry.ID, logEntry.AttemptCount, logEntry.LastError, nil, true)))
			continue
		}
		paid, err := service.Store.IsDuePaid(logEntry.SubscriptionID, logEntry.DueDate)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		if paid {
			failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationCanceled(logEntry.ID)))
			continue
		}
		subscription, err := service.Store.GetSubscription(logEntry.SubscriptionID)
		if err != nil {
			if err == sql.ErrNoRows {
				failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationFailure(logEntry.ID, logEntry.AttemptCount, "subscription missing", nil, true)))
				continue
			}
			return errors.Join(append(failures, err)...)
		}
		if isPlusSubscription(subscription) {
			failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationFailure(
				logEntry.ID,
				logEntry.AttemptCount+1,
				"Plus rentals do not send customer email",
				nil,
				true,
			)))
			continue
		}
		valid, checkErr := service.notificationMatchesCurrentBoundary(subscription, logEntry)
		if checkErr != nil {
			return checkErr
		}
		if !valid {
			failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationCanceled(logEntry.ID)))
			continue
		}
		if !ok {
			logEntry.AttemptCount++
			failures = append(failures, errors.New("smtp is not configured"), service.failWithRetry(logEntry, "smtp is not configured"))
			continue
		}
		customerEmail := strings.TrimSpace(subscription.CustomerEmail)
		if customerEmail == "" {
			logEntry.AttemptCount = logEntry.AttemptCount + 1
			failures = append(failures, errors.New("customer email missing"), service.failWithRetry(logEntry, "customer email missing"))
			continue
		}
		dueAt, err := parseTemplateDueDate(logEntry.DueDate)
		if err != nil {
			logEntry.AttemptCount = logEntry.AttemptCount + 1
			failures = append(failures, err, service.failWithRetry(logEntry, err.Error()))
			continue
		}
		var message string
		if logEntry.Kind == model.NotificationKindPriceIncreaseNotice {
			message, err = service.renderPriceIncreaseAdvanceNoticeForDueDate(subscription, dueAt)
		} else {
			message, err = service.renderCustomerEmailForDueDate(subscription, dueAt)
		}
		if err != nil {
			logEntry.AttemptCount = logEntry.AttemptCount + 1
			failures = append(failures, err, service.failWithRetry(logEntry, err.Error()))
			continue
		}
		subject := customerEmailSubjectForNotification(subscription, dueAt, logEntry.Kind)
		current, err = service.Store.GetNotificationLogByID(logEntry.ID)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		if current.Status != model.NotificationStatusPending {
			continue
		}
		if err := sendCustomerSMTP(ctx, sender, customerEmail, subject, message); err != nil {
			logEntry.AttemptCount = logEntry.AttemptCount + 1
			failures = append(failures, err, service.failWithRetry(logEntry, err.Error()))
			continue
		}
		failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationSuccess(logEntry.ID, logEntry.AttemptCount+1)))
	}
	return errors.Join(failures...)
}

type smtpAddressedSender interface {
	SendTo(ctx context.Context, recipients []string, title string, message string) error
}

type smtpHTMLAddressedSender interface {
	SendHTMLTo(
		ctx context.Context,
		recipients []string,
		title string,
		plainText string,
		htmlBody string,
	) error
}

func sendCustomerSMTP(ctx context.Context, sender notify.Sender, recipient string, title string, message string) error {
	if addressed, ok := sender.(smtpHTMLAddressedSender); ok {
		return addressed.SendHTMLTo(
			ctx,
			[]string{recipient},
			title,
			message,
			notify.BuildCustomerEmailHTML(message),
		)
	}
	if addressed, ok := sender.(smtpAddressedSender); ok {
		return addressed.SendTo(ctx, []string{recipient}, title, message)
	}
	return sender.Send(ctx, title, message)
}

func (service *SubscriptionService) attemptDigestSend(ctx context.Context, channel string, logEntries []model.NotificationLog) error {
	_, registry := service.runtimeConfigSnapshot()
	sender, ok := registry.Get(channel)
	var failures []error

	type digestItem struct {
		logEntry     model.NotificationLog
		subscription model.Subscription
		message      string
	}
	items := make([]digestItem, 0, len(logEntries))
	for _, logEntry := range logEntries {
		current, err := service.Store.GetNotificationLogByID(logEntry.ID)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		logEntry = current
		if logEntry.Status != model.NotificationStatusPending {
			continue
		}
		if logEntry.AttemptCount >= maxAttempts {
			failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationFailure(logEntry.ID, logEntry.AttemptCount, logEntry.LastError, nil, true)))
			continue
		}
		paid, err := service.Store.IsDuePaid(logEntry.SubscriptionID, logEntry.DueDate)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		if paid {
			failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationCanceled(logEntry.ID)))
			continue
		}
		subscription, err := service.Store.GetSubscription(logEntry.SubscriptionID)
		if err != nil {
			if err == sql.ErrNoRows {
				failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationFailure(logEntry.ID, logEntry.AttemptCount, "subscription missing", nil, true)))
				continue
			}
			return errors.Join(append(failures, err)...)
		}
		valid, checkErr := service.notificationMatchesCurrentBoundary(subscription, logEntry)
		if checkErr != nil {
			return checkErr
		}
		if !valid {
			failures = append(failures, notificationStateError(logEntry.ID, service.Store.MarkNotificationCanceled(logEntry.ID)))
			continue
		}
		if !ok {
			logEntry.AttemptCount++
			failures = append(failures, errors.New("channel not configured"), service.failWithRetry(logEntry, "channel not configured"))
			continue
		}
		dueAt, err := parseTemplateDueDate(logEntry.DueDate)
		if err != nil {
			logEntry.AttemptCount = logEntry.AttemptCount + 1
			failures = append(failures, err, service.failWithRetry(logEntry, err.Error()))
			continue
		}
		message, err := service.renderMessageForDueDate(subscription, dueAt)
		if err != nil {
			logEntry.AttemptCount = logEntry.AttemptCount + 1
			failures = append(failures, err, service.failWithRetry(logEntry, err.Error()))
			continue
		}
		items = append(items, digestItem{
			logEntry:     logEntry,
			subscription: subscription,
			message:      message,
		})
	}
	if len(items) == 0 {
		return errors.Join(failures...)
	}
	ready := items[:0]
	for _, item := range items {
		current, err := service.Store.GetNotificationLogByID(item.logEntry.ID)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		if current.Status == model.NotificationStatusPending {
			item.logEntry = current
			ready = append(ready, item)
		}
	}
	items = ready
	if len(items) == 0 {
		return errors.Join(failures...)
	}

	seenSubscription := map[int64]struct{}{}
	parts := make([]string, 0)
	for _, item := range items {
		if _, exists := seenSubscription[item.subscription.ID]; exists {
			continue
		}
		seenSubscription[item.subscription.ID] = struct{}{}
		parts = append(parts, item.message)
	}

	body := buildDigestBody(parts)
	title := digestTitle(len(parts))

	if err := sender.Send(ctx, title, body); err != nil {
		failures = append(failures, err)
		for _, item := range items {
			logEntry := item.logEntry
			logEntry.AttemptCount = logEntry.AttemptCount + 1
			failures = append(failures, service.failWithRetry(logEntry, err.Error()))
		}
		return errors.Join(failures...)
	}
	for _, item := range items {
		failures = append(failures, notificationStateError(item.logEntry.ID, service.Store.MarkNotificationSuccess(item.logEntry.ID, item.logEntry.AttemptCount+1)))
	}
	return errors.Join(failures...)
}

func (service *SubscriptionService) notificationMatchesCurrentBoundary(
	subscription model.Subscription,
	logEntry model.NotificationLog,
) (bool, error) {
	if subscription.RenewalDeferredAt != nil {
		return false, nil
	}
	schedule, err := subscription.BillingSchedule()
	if err != nil {
		return false, err
	}
	valid, err := schedule.IsDueDate(logEntry.DueDate)
	if err != nil || !valid {
		return valid, err
	}
	if logEntry.Kind == model.NotificationKindPriceIncreaseNotice {
		return priceChangeAppliesForDueDate(subscription, logEntry.DueDate), nil
	}
	return service.Store.IsCurrentFirstUnpaidDueDate(subscription, logEntry.DueDate, service.now())
}

// buildDigestBody joins rendered Team renewal and Plus renewal-rental messages.
func buildDigestBody(parts []string) string {
	return strings.Join(parts, "\n\n----------\n\n")
}

func digestTitle(count int) string {
	if count <= 1 {
		return "订阅到期收款"
	}
	return fmt.Sprintf("订阅到期收款（%d 条）", count)
}

func (service *SubscriptionService) failWithRetry(logEntry model.NotificationLog, lastError string) error {
	attemptCount := logEntry.AttemptCount
	if attemptCount == 0 {
		attemptCount = 1
	}
	if attemptCount >= maxAttempts {
		return notificationStateError(logEntry.ID, service.Store.MarkNotificationFailure(logEntry.ID, attemptCount, lastError, nil, true))
	}
	// Exponential backoff: 1m, 2m, 4m, 8m, 16m based on attempt number.
	delayMinutes := 1 << (attemptCount - 1)
	if delayMinutes > 16 {
		delayMinutes = 16
	}
	nextRetry := service.now().UTC().Add(time.Duration(delayMinutes) * time.Minute)
	return notificationStateError(logEntry.ID, service.Store.MarkNotificationFailure(logEntry.ID, attemptCount, lastError, &nextRetry, false))
}

func notificationStateError(logID int64, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("persist notification %d state: %w", logID, err)
}
