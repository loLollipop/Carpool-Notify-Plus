package service

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"carpool-notify/internal/cycle"
	"carpool-notify/internal/db"
	"carpool-notify/internal/model"
)

const (
	customerBenefitCooldownDays    = 90
	customerBenefitLeadDays        = 7
	customerBenefitOutcomeGrace    = 7
	maximumBenefitSelection        = 200
	maximumBenefitNameRunes        = 80
	maximumBenefitNoteRunes        = 500
	maximumBenefitAmountCents      = int64(10_000_000)
	maximumBenefitExtensionDays    = 365
	minimumBenefitOperationKeyLen  = 16
	maximumBenefitOperationKeyLen  = 128
	minimumBetaBinomialOutcomes    = 20
	minimumSurvivalOutcomes        = 100
	minimumSurvivalChurns          = 10
	minimumBGNBDRepeatCustomers    = 50
	minimumUpliftEvaluatedBenefits = 40
	customerLifecycleMonths        = 6
)

type CustomerBenefitCandidate struct {
	BusinessType             string                    `json:"business_type"`
	ExtensionOnly            bool                      `json:"extension_only"`
	MinimumCurrentPriceCents int64                     `json:"minimum_current_price_cents"`
	SubscriptionID           int64                     `json:"subscription_id"`
	SubscriptionIDs          []int64                   `json:"subscription_ids"`
	CustomerEmail            string                    `json:"customer_email"`
	CustomerWechat           string                    `json:"customer_wechat"`
	DisplayName              string                    `json:"display_name"`
	CustomerTier             string                    `json:"customer_tier"`
	SeatCount                int                       `json:"seat_count"`
	CurrentCycleValueCents   int64                     `json:"current_cycle_value_cents"`
	MonthlyValueCents        int64                     `json:"monthly_value_cents"`
	RenewalCount             int                       `json:"renewal_count"`
	RelationshipDays         int                       `json:"relationship_days"`
	NextDueDate              string                    `json:"next_due_date"`
	LastPaidDate             string                    `json:"last_paid_date"`
	LastBenefitDate          string                    `json:"last_benefit_date"`
	NextEligibleDate         string                    `json:"next_eligible_date"`
	RecommendedDate          string                    `json:"recommended_date"`
	ReasonCode               string                    `json:"reason_code"`
	SuggestedBenefitType     string                    `json:"suggested_benefit_type"`
	Status                   string                    `json:"status"`
	Recommended              bool                      `json:"recommended"`
	Selectable               bool                      `json:"selectable"`
	ExtensionReviewSnapshots []ExtensionReviewSnapshot `json:"extension_review_snapshots"`
}

type CustomerBenefitView struct {
	model.CustomerBenefit
	BusinessType        string `json:"business_type"`
	Outcome             string `json:"outcome"`
	RenewedSeatCount    int    `json:"renewed_seat_count"`
	ExpectedSeatCount   int    `json:"expected_seat_count"`
	RetainedSeatPercent int    `json:"retained_seat_percent"`
	ExtensionRevisable  bool   `json:"extension_revisable"`
}

type CustomerCareSummary struct {
	CustomerCount            int   `json:"customer_count"`
	RecommendedCount         int   `json:"recommended_count"`
	UpcomingCount            int   `json:"upcoming_count"`
	BenefitCount             int   `json:"benefit_count"`
	TotalActualCostCents     int64 `json:"total_actual_cost_cents"`
	TotalPerceivedValueCents int64 `json:"total_perceived_value_cents"`
	EvaluatedBenefitCount    int   `json:"evaluated_benefit_count"`
	RenewedAfterBenefitCount int   `json:"renewed_after_benefit_count"`
	PartiallyRenewedCount    int   `json:"partially_renewed_count"`
	RetainedSeatCount        int   `json:"retained_seat_count"`
	ExpectedSeatCount        int   `json:"expected_seat_count"`
}

type ForecastModelReadiness struct {
	Key             string `json:"key"`
	Status          string `json:"status"`
	CurrentSamples  int    `json:"current_samples"`
	RequiredSamples int    `json:"required_samples"`
	DetailCode      string `json:"detail_code"`
}

type CustomerLifecycleOutcome struct {
	Date string `json:"date"`
	Kind string `json:"kind"`
}

type CustomerLifecycleMonth struct {
	Month               string                     `json:"month"`
	NewSeatCount        int                        `json:"new_seat_count"`
	RenewalSuccessCount int                        `json:"renewal_success_count"`
	NaturalChurnCount   int                        `json:"natural_churn_count"`
	ActiveSeatCount     int                        `json:"active_seat_count"`
	TotalSeatCount      int                        `json:"total_seat_count"`
	Outcomes            []CustomerLifecycleOutcome `json:"outcomes"`
}

type PredictionReadiness struct {
	ActiveModel                 string                   `json:"active_model"`
	RenewalOutcomeCount         int                      `json:"renewal_outcome_count"`
	RenewalSuccessCount         int                      `json:"renewal_success_count"`
	ChurnOutcomeCount           int                      `json:"churn_outcome_count"`
	FirstCycleSubscriptionCount int                      `json:"first_cycle_subscription_count"`
	RepeatSubscriptionCount     int                      `json:"repeat_subscription_count"`
	RepeatCustomerCount         int                      `json:"repeat_customer_count"`
	EstimatedRenewalPercent     *int                     `json:"estimated_renewal_percent"`
	EstimateLowPercent          *int                     `json:"estimate_low_percent"`
	EstimateHighPercent         *int                     `json:"estimate_high_percent"`
	Models                      []ForecastModelReadiness `json:"models"`
	Lifecycle                   []CustomerLifecycleMonth `json:"lifecycle"`
}

type CustomerCareCenter struct {
	Summary    CustomerCareSummary        `json:"summary"`
	Candidates []CustomerBenefitCandidate `json:"candidates"`
	History    []CustomerBenefitView      `json:"history"`
	Prediction PredictionReadiness        `json:"prediction"`
}

type RecordCustomerBenefitsInput struct {
	SubscriptionIDs          []int64
	BenefitType              string
	BenefitName              string
	OperationKey             string
	ExtensionDays            int
	ExtensionUntil           string
	PriceDiscountYuan        string
	ActualCostYuan           string
	PerceivedValueYuan       string
	BenefitDate              string
	Note                     string
	ExtensionReviewSnapshots []ExtensionReviewSnapshot
}

// ExtensionReviewSnapshot is the subscription version and unpaid boundary the
// operator actually saw before opening the extension confirmation dialog.
type ExtensionReviewSnapshot struct {
	SubscriptionID    int64  `json:"subscription_id"`
	ExpectedUpdatedAt string `json:"expected_updated_at"`
	ExpectedDueDate   string `json:"expected_due_date"`
}

type customerBenefitGroup struct {
	ID      int64
	Members []PricingCandidate
}

func (service *SubscriptionService) buildCustomerCare(
	candidates []PricingCandidate,
) (CustomerCareCenter, error) {
	benefits, err := service.Store.ListCustomerBenefits()
	if err != nil {
		return CustomerCareCenter{}, err
	}
	effectiveBenefits := make([]model.CustomerBenefit, 0, len(benefits))
	for _, benefit := range benefits {
		if benefit.IsEffectiveForReporting() {
			effectiveBenefits = append(effectiveBenefits, benefit)
		}
	}
	bills, err := service.Store.ListBills()
	if err != nil {
		return CustomerCareCenter{}, err
	}
	afterSalesCases, err := service.Store.ListAfterSalesCases()
	if err != nil {
		return CustomerCareCenter{}, err
	}
	activeSubscriptions, err := service.Store.ListSubscriptions()
	if err != nil {
		return CustomerCareCenter{}, err
	}
	archivedSubscriptions, err := service.Store.ListArchivedSubscriptions()
	if err != nil {
		return CustomerCareCenter{}, err
	}
	activeSubscriptionsByID := make(map[int64]model.Subscription, len(activeSubscriptions))
	revisableExtensionBenefitIDs := make(map[int64]struct{}, len(activeSubscriptions))
	for _, subscription := range activeSubscriptions {
		activeSubscriptionsByID[subscription.ID] = subscription
		if !subscription.IsResale &&
			subscription.CancellationRequestedAt == nil && subscription.CancellationCaseID == 0 &&
			len(subscription.DueExtensions) > 0 {
			lastExtension := subscription.DueExtensions[len(subscription.DueExtensions)-1]
			revisableExtensionBenefitIDs[lastExtension.CustomerBenefitID] = struct{}{}
		}
	}

	refundedBillIDs := fullyRefundedBillIDs(afterSalesCases, bills)
	views := buildCustomerBenefitViews(
		benefits,
		bills,
		refundedBillIDs,
		activeSubscriptions,
		archivedSubscriptions,
		service.now(),
		revisableExtensionBenefitIDs,
	)
	effectiveViews := buildCustomerBenefitViews(
		effectiveBenefits, bills, refundedBillIDs, activeSubscriptions, archivedSubscriptions, service.now(),
		revisableExtensionBenefitIDs,
	)
	groups := groupCustomerCareCandidates(candidates)
	// Plus care uses the rental's own ledger. It must not enter Team market
	// pricing or merge the rented account email into a Team customer identity.
	for _, subscription := range activeSubscriptions {
		if !isPlusSubscription(subscription) {
			continue
		}
		paidDates := make([]string, 0)
		paidCount := 0
		lastPaid := ""
		for _, bill := range bills {
			if bill.SubscriptionID == subscription.ID {
				paidDates = append(paidDates, bill.DueDate)
				if _, refunded := refundedBillIDs[bill.ID]; !refunded {
					paidCount++
					lastPaid = laterDate(lastPaid, bill.DueDate)
				}
			}
		}
		view, err := service.buildViewWithPaidDueDates(subscription, service.now(), "", paidDates, nil)
		if err != nil {
			return CustomerCareCenter{}, err
		}
		monthly := subscription.PricePerPersonCents
		numerator, denominator := monthlyCycleFactor(subscription, service.now())
		if denominator > 0 {
			monthly = monthly * numerator / denominator
		}
		member := PricingCandidate{SubscriptionID: subscription.ID, CustomerGroupID: subscription.ID,
			Name: subscription.Name, CustomerEmail: subscription.CustomerEmail, CustomerWechat: subscription.CustomerWechat,
			CurrentPriceCents: subscription.PricePerPersonCents, MonthlyRevenueCents: monthly,
			CustomerGroupMonthlyRevenueCents: monthly, CustomerTier: "mainstay", NextDueDate: view.NextDueDate,
			RenewalCount: maxInt(paidCount-1, 0), LastPaidDate: lastPaid,
			RelationshipDays: subscriptionRelationshipDays(subscription, service.now())}
		if subscription.CancellationRequestedAt != nil || subscription.CancellationCaseID != 0 {
			member.BlockedCode = "after_sales"
		}
		for _, caseItem := range afterSalesCases {
			if caseItem.SubscriptionID == subscription.ID &&
				(caseItem.Status == model.AfterSalesStatusPending || caseItem.Status == model.AfterSalesStatusReview) {
				member.BlockedCode = "after_sales"
			}
		}
		groups = append(groups, customerBenefitGroup{ID: subscription.ID, Members: []PricingCandidate{member}})
	}
	careCandidates := make([]CustomerBenefitCandidate, 0, len(groups))
	for _, group := range groups {
		groupBusiness := activeSubscriptionsByID[group.Members[0].SubscriptionID].BusinessType
		groupBenefits := benefitsForCustomerGroup(group, effectiveBenefits)
		filteredBenefits := make([]model.CustomerBenefit, 0, len(groupBenefits))
		allSubscriptions := append(append([]model.Subscription(nil), activeSubscriptions...), archivedSubscriptions...)
		for _, benefit := range groupBenefits {
			if groupBusiness == model.SubscriptionBusinessPlus {
				if benefit.SubscriptionID == group.Members[0].SubscriptionID {
					filteredBenefits = append(filteredBenefits, benefit)
				}
			} else if benefitBusinessType(benefit.SubscriptionID, allSubscriptions) != model.SubscriptionBusinessPlus {
				filteredBenefits = append(filteredBenefits, benefit)
			}
		}
		groupBenefits = filteredBenefits
		sort.SliceStable(groupBenefits, func(left int, right int) bool {
			if groupBenefits[left].BenefitDate != groupBenefits[right].BenefitDate {
				return groupBenefits[left].BenefitDate > groupBenefits[right].BenefitDate
			}
			return groupBenefits[left].ID > groupBenefits[right].ID
		})
		candidate := buildCustomerBenefitCandidate(group, groupBenefits, service.now())
		candidate.BusinessType = activeSubscriptionsByID[candidate.SubscriptionID].BusinessType
		candidate.ExtensionOnly = isOneMonthRental(activeSubscriptionsByID[candidate.SubscriptionID])
		for _, member := range group.Members {
			subscription, exists := activeSubscriptionsByID[member.SubscriptionID]
			if !exists {
				continue
			}
			candidate.ExtensionReviewSnapshots = append(candidate.ExtensionReviewSnapshots, ExtensionReviewSnapshot{
				SubscriptionID:    member.SubscriptionID,
				ExpectedUpdatedAt: subscription.UpdatedAt.Format(time.RFC3339Nano),
				ExpectedDueDate:   member.NextDueDate,
			})
		}
		careCandidates = append(careCandidates, candidate)
	}
	sortCustomerBenefitCandidates(careCandidates)

	center := CustomerCareCenter{
		Candidates: careCandidates,
		History:    views,
		Prediction: buildPredictionReadiness(
			activeSubscriptions,
			archivedSubscriptions,
			bills,
			afterSalesCases,
			effectiveViews,
			service.now(),
		),
	}
	center.Summary.CustomerCount = len(careCandidates)
	center.Summary.BenefitCount = len(effectiveBenefits)
	for _, candidate := range careCandidates {
		if candidate.Recommended {
			center.Summary.RecommendedCount++
		} else if candidate.Status == "upcoming" {
			center.Summary.UpcomingCount++
		}
	}
	for _, benefit := range effectiveBenefits {
		center.Summary.TotalActualCostCents += benefit.ActualCostCents
		center.Summary.TotalPerceivedValueCents += benefit.PerceivedValueCents
	}
	for _, view := range effectiveViews {
		if view.Outcome == "pending" {
			continue
		}
		center.Summary.EvaluatedBenefitCount++
		center.Summary.RetainedSeatCount += view.RenewedSeatCount
		center.Summary.ExpectedSeatCount += view.ExpectedSeatCount
		if view.Outcome == "renewed" {
			center.Summary.RenewedAfterBenefitCount++
		} else if view.Outcome == "partially_renewed" {
			center.Summary.PartiallyRenewedCount++
		}
	}
	return center, nil
}

func benefitsForCustomerGroup(
	group customerBenefitGroup,
	benefits []model.CustomerBenefit,
) []model.CustomerBenefit {
	subscriptionIDs := make(map[int64]struct{}, len(group.Members))
	emails := make(map[string]struct{})
	wechats := make(map[string]struct{})
	for _, member := range group.Members {
		subscriptionIDs[member.SubscriptionID] = struct{}{}
		if email := normalizeCustomerIdentity(member.CustomerEmail); email != "" {
			emails[email] = struct{}{}
		}
		if wechat := normalizeCustomerIdentity(member.CustomerWechat); wechat != "" {
			wechats[wechat] = struct{}{}
		}
	}
	matched := make([]model.CustomerBenefit, 0)
	for _, benefit := range benefits {
		_, subscriptionMatches := subscriptionIDs[benefit.SubscriptionID]
		_, emailMatches := emails[normalizeCustomerIdentity(benefit.CustomerEmailSnapshot)]
		_, wechatMatches := wechats[normalizeCustomerIdentity(benefit.CustomerWechatSnapshot)]
		if subscriptionMatches ||
			(normalizeCustomerIdentity(benefit.CustomerEmailSnapshot) != "" && emailMatches) ||
			(normalizeCustomerIdentity(benefit.CustomerWechatSnapshot) != "" && wechatMatches) {
			matched = append(matched, benefit)
		}
	}
	return matched
}

func groupCustomerCareCandidates(candidates []PricingCandidate) []customerBenefitGroup {
	grouped := make(map[int64][]PricingCandidate)
	for index, candidate := range candidates {
		groupID := candidate.CustomerGroupID
		if groupID <= 0 {
			groupID = -int64(index + 1)
		}
		grouped[groupID] = append(grouped[groupID], candidate)
	}
	groups := make([]customerBenefitGroup, 0, len(grouped))
	for groupID, members := range grouped {
		sort.SliceStable(members, func(left int, right int) bool {
			return members[left].SubscriptionID < members[right].SubscriptionID
		})
		groups = append(groups, customerBenefitGroup{ID: groupID, Members: members})
	}
	sort.SliceStable(groups, func(left int, right int) bool {
		return groups[left].Members[0].SubscriptionID < groups[right].Members[0].SubscriptionID
	})
	return groups
}

func buildCustomerBenefitCandidate(
	group customerBenefitGroup,
	benefits []model.CustomerBenefit,
	now time.Time,
) CustomerBenefitCandidate {
	representative := group.Members[0]
	candidate := CustomerBenefitCandidate{
		MinimumCurrentPriceCents: maxInt64(representative.CurrentPriceCents, 0),
		SubscriptionID:           representative.SubscriptionID,
		SubscriptionIDs:          make([]int64, 0, len(group.Members)),
		CustomerEmail:            representative.CustomerEmail,
		CustomerWechat:           representative.CustomerWechat,
		DisplayName:              representative.Name,
		CustomerTier:             representative.CustomerTier,
		SeatCount:                len(group.Members),
		CurrentCycleValueCents:   representative.CustomerGroupMonthlyRevenueCents,
		MonthlyValueCents:        representative.CustomerGroupMonthlyRevenueCents,
		Selectable:               true,
		Status:                   "hold",
		ReasonCode:               "manual_review",
		SuggestedBenefitType:     model.CustomerBenefitTypeExtension,
	}
	if candidate.MonthlyValueCents <= 0 {
		for _, member := range group.Members {
			candidate.MonthlyValueCents += maxInt64(member.MonthlyRevenueCents, 0)
		}
	}
	// Keep the old field as a response alias while clients migrate. Both values
	// now have one auditable meaning: normalized monthly customer revenue.
	candidate.CurrentCycleValueCents = candidate.MonthlyValueCents
	for _, member := range group.Members {
		candidate.MinimumCurrentPriceCents = minInt64(candidate.MinimumCurrentPriceCents, maxInt64(member.CurrentPriceCents, 0))
		candidate.SubscriptionIDs = append(candidate.SubscriptionIDs, member.SubscriptionID)
		if candidate.CustomerEmail == "" && member.CustomerEmail != "" {
			candidate.CustomerEmail = member.CustomerEmail
		}
		if candidate.CustomerWechat == "" && member.CustomerWechat != "" {
			candidate.CustomerWechat = member.CustomerWechat
		}
		candidate.RenewalCount = maxInt(candidate.RenewalCount, member.RenewalCount)
		candidate.RelationshipDays = maxInt(candidate.RelationshipDays, member.RelationshipDays)
		candidate.NextDueDate = earlierNonEmptyDate(candidate.NextDueDate, member.NextDueDate)
		candidate.LastPaidDate = laterDate(candidate.LastPaidDate, member.LastPaidDate)
	}
	if strings.TrimSpace(candidate.CustomerEmail) != "" {
		candidate.DisplayName = candidate.CustomerEmail
	} else if strings.TrimSpace(candidate.CustomerWechat) != "" {
		candidate.DisplayName = candidate.CustomerWechat
	}

	today := cycle.StartOfDay(now)
	lastBenefit := model.CustomerBenefit{}
	if len(benefits) > 0 {
		lastBenefit = benefits[0]
		candidate.LastBenefitDate = lastBenefit.BenefitDate
		if deliveredAt, err := time.ParseInLocation("2006-01-02", lastBenefit.BenefitDate, cycle.Location); err == nil {
			candidate.NextEligibleDate = cycle.FormatDate(
				cycle.StartOfDay(deliveredAt).AddDate(0, 0, customerBenefitCooldownDays),
			)
		}
	}

	activeAfterSales := false
	recoveringAfterSales := false
	latestIncreaseDate := ""
	increaseAccepted := false
	for _, member := range group.Members {
		if member.BlockedCode == "after_sales" || member.BlockedCode == "account_banned" {
			activeAfterSales = true
		}
		if member.BlockedCode == "after_sales_recovery" {
			recoveringAfterSales = true
		}
		if member.PaidPeriodsAfterIncrease > 0 {
			increaseAccepted = true
			latestIncreaseDate = laterDate(latestIncreaseDate, member.LastPriceIncreaseDate)
		}
	}
	if activeAfterSales {
		candidate.Selectable = false
		candidate.Status = "blocked"
		candidate.ReasonCode = "service_in_progress"
		return candidate
	}
	if candidate.NextEligibleDate != "" && candidate.NextEligibleDate > cycle.FormatDate(today) {
		// The cooldown controls recommendations, not an operator's decision to
		// give another benefit. Distinct deliveries are guarded by operation keys.
		candidate.Status = "cooldown"
		candidate.ReasonCode = "benefit_cooldown"
		candidate.RecommendedDate = candidate.NextEligibleDate
		return candidate
	}
	if recoveringAfterSales && !hasAnyBenefitTypeAfter(
		benefits,
		latestRecoveryStart(group.Members),
		model.CustomerBenefitTypeServiceRecovery,
		model.CustomerBenefitTypeExtension,
	) {
		markBenefitRecommendation(
			&candidate,
			today,
			"service_recovery",
			model.CustomerBenefitTypeExtension,
			today,
		)
		return candidate
	}
	if candidate.RenewalCount <= 0 {
		candidate.Status = "observe"
		candidate.ReasonCode = "first_cycle_observe"
		candidate.SuggestedBenefitType = model.CustomerBenefitTypeExtension
		candidate.RecommendedDate = candidate.NextDueDate
		return candidate
	}
	if increaseAccepted && !hasAnyBenefitTypeAfter(
		benefits,
		latestIncreaseDate,
		model.CustomerBenefitTypePriceIncrease,
		model.CustomerBenefitTypePriceDiscount,
	) {
		markBenefitRecommendation(
			&candidate,
			today,
			"increase_accepted",
			model.CustomerBenefitTypePriceDiscount,
			today,
		)
		return candidate
	}
	if candidate.CustomerTier == "optimize" && candidate.SeatCount <= 1 {
		candidate.Status = "hold"
		candidate.ReasonCode = "optimize_no_subsidy"
		return candidate
	}

	recommendedAt := benefitDateBeforeNextRenewal(candidate.NextDueDate, today)
	reasonCode := "repeat_retention"
	benefitType := model.CustomerBenefitTypeExtension
	if candidate.RenewalCount == 1 && !hasAnyBenefitType(
		benefits,
		model.CustomerBenefitTypeRenewalMilestone,
		model.CustomerBenefitTypeExtension,
	) {
		reasonCode = "first_renewal"
		if lastPaidAt, err := time.ParseInLocation("2006-01-02", candidate.LastPaidDate, cycle.Location); err == nil &&
			today.Sub(cycle.StartOfDay(lastPaidAt)) <= 14*24*time.Hour {
			recommendedAt = today
		}
	} else if candidate.CustomerTier == "core" || candidate.SeatCount > 1 {
		reasonCode = "core_retention"
	}
	markBenefitRecommendation(&candidate, today, reasonCode, benefitType, recommendedAt)
	return candidate
}

func markBenefitRecommendation(
	candidate *CustomerBenefitCandidate,
	today time.Time,
	reasonCode string,
	benefitType string,
	recommendedAt time.Time,
) {
	if recommendedAt.IsZero() {
		recommendedAt = today
	}
	candidate.ReasonCode = reasonCode
	candidate.SuggestedBenefitType = benefitType
	candidate.RecommendedDate = cycle.FormatDate(recommendedAt)
	if cycle.StartOfDay(recommendedAt).After(today) {
		candidate.Status = "upcoming"
		return
	}
	candidate.Status = "recommended"
	candidate.Recommended = true
}

func benefitDateBeforeNextRenewal(nextDueDate string, today time.Time) time.Time {
	dueAt, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(nextDueDate), cycle.Location)
	if err != nil {
		return today
	}
	recommendedAt := cycle.StartOfDay(dueAt).AddDate(0, 0, -customerBenefitLeadDays)
	if recommendedAt.Before(today) {
		return today
	}
	return recommendedAt
}

func latestRecoveryStart(members []PricingCandidate) string {
	latest := ""
	for _, member := range members {
		if member.BlockedCode != "after_sales_recovery" || member.NextReviewDate == "" {
			continue
		}
		reviewAt, err := time.ParseInLocation("2006-01-02", member.NextReviewDate, cycle.Location)
		if err != nil {
			continue
		}
		latest = laterDate(latest, cycle.FormatDate(reviewAt.AddDate(0, 0, -repricingAfterSalesRecoveryDays)))
	}
	return latest
}

func hasAnyBenefitType(benefits []model.CustomerBenefit, benefitTypes ...string) bool {
	for _, benefit := range benefits {
		for _, benefitType := range benefitTypes {
			if benefit.BenefitType == benefitType {
				return true
			}
		}
	}
	return false
}

func hasAnyBenefitTypeAfter(benefits []model.CustomerBenefit, date string, benefitTypes ...string) bool {
	for _, benefit := range benefits {
		if date != "" && benefit.BenefitDate < date {
			continue
		}
		for _, benefitType := range benefitTypes {
			if benefit.BenefitType == benefitType {
				return true
			}
		}
	}
	return false
}

func earlierNonEmptyDate(left string, right string) string {
	if left == "" || (right != "" && right < left) {
		return right
	}
	return left
}

func laterDate(left string, right string) string {
	if right > left {
		return right
	}
	return left
}

func sortCustomerBenefitCandidates(candidates []CustomerBenefitCandidate) {
	statusOrder := map[string]int{
		"recommended": 0,
		"upcoming":    1,
		"observe":     2,
		"cooldown":    3,
		"hold":        4,
		"blocked":     5,
	}
	sort.SliceStable(candidates, func(left int, right int) bool {
		leftOrder := statusOrder[candidates[left].Status]
		rightOrder := statusOrder[candidates[right].Status]
		if leftOrder != rightOrder {
			return leftOrder < rightOrder
		}
		if candidates[left].CurrentCycleValueCents != candidates[right].CurrentCycleValueCents {
			return candidates[left].CurrentCycleValueCents > candidates[right].CurrentCycleValueCents
		}
		return candidates[left].SubscriptionID < candidates[right].SubscriptionID
	})
}

func fullyRefundedBillIDs(
	cases []model.AfterSalesCase,
	bills []model.Bill,
) map[int64]struct{} {
	billAmounts := make(map[int64]int64, len(bills))
	for _, bill := range bills {
		billAmounts[bill.ID] = bill.AmountCents
	}
	refundTotals := make(map[int64]int64)
	for _, caseItem := range cases {
		if caseItem.Status == model.AfterSalesStatusRefunded && caseItem.BillID > 0 {
			refundTotals[caseItem.BillID] += caseItem.RefundAmountCents
		}
	}
	fullyRefunded := make(map[int64]struct{})
	for billID, refundCents := range refundTotals {
		billAmountCents := billAmounts[billID]
		if billAmountCents > 0 && refundCents >= billAmountCents {
			fullyRefunded[billID] = struct{}{}
		}
	}
	return fullyRefunded
}

func buildCustomerBenefitViews(
	benefits []model.CustomerBenefit,
	bills []model.Bill,
	refundedBillIDs map[int64]struct{},
	activeSubscriptions []model.Subscription,
	archivedSubscriptions []model.Subscription,
	now time.Time,
	revisableExtensionBenefitIDs map[int64]struct{},
) []CustomerBenefitView {
	allSubscriptions := append(
		append(make([]model.Subscription, 0, len(activeSubscriptions)+len(archivedSubscriptions)), activeSubscriptions...),
		archivedSubscriptions...,
	)
	billsBySubscription := make(map[int64][]model.Bill)
	for _, bill := range bills {
		if _, refunded := refundedBillIDs[bill.ID]; refunded {
			continue
		}
		billsBySubscription[bill.SubscriptionID] = append(billsBySubscription[bill.SubscriptionID], bill)
	}
	views := make([]CustomerBenefitView, 0, len(benefits))
	for _, benefit := range benefits {
		outcome := customerBenefitOutcome(benefit, allSubscriptions, billsBySubscription, now)
		_, extensionRevisable := revisableExtensionBenefitIDs[benefit.ID]
		views = append(views, CustomerBenefitView{
			CustomerBenefit:     benefit,
			BusinessType:        benefitBusinessType(benefit.SubscriptionID, allSubscriptions),
			Outcome:             outcome.Status,
			RenewedSeatCount:    outcome.RenewedSeatCount,
			ExpectedSeatCount:   outcome.ExpectedSeatCount,
			RetainedSeatPercent: outcome.RetainedSeatPercent,
			ExtensionRevisable:  extensionRevisable,
		})
	}
	return views
}

func benefitBusinessType(subscriptionID int64, subscriptions []model.Subscription) string {
	for _, subscription := range subscriptions {
		if subscription.ID == subscriptionID && isPlusSubscription(subscription) {
			return model.SubscriptionBusinessPlus
		}
	}
	return model.SubscriptionBusinessTeam
}

type customerBenefitOutcomeResult struct {
	Status              string
	RenewedSeatCount    int
	ExpectedSeatCount   int
	RetainedSeatPercent int
}

func customerBenefitOutcome(
	benefit model.CustomerBenefit,
	subscriptions []model.Subscription,
	billsBySubscription map[int64][]model.Bill,
	now time.Time,
) customerBenefitOutcomeResult {
	expectedSeatCount := maxInt(benefit.CustomerGroupSizeSnapshot, 1)
	result := customerBenefitOutcomeResult{
		Status:            "pending",
		ExpectedSeatCount: expectedSeatCount,
	}
	dueAt, err := time.ParseInLocation("2006-01-02", benefit.NextDueDateSnapshot, cycle.Location)
	if err != nil {
		return result
	}
	matchingSubscriptionIDs := map[int64]struct{}{benefit.SubscriptionID: {}}
	subscriptionsByID := make(map[int64]model.Subscription, len(subscriptions))
	for _, subscription := range subscriptions {
		subscriptionsByID[subscription.ID] = subscription
	}
	dueByID := make(map[int64]string)
	lastBillByID := make(map[int64]int64)
	if len(benefit.ObservationSeats) > 0 {
		matchingSubscriptionIDs = make(map[int64]struct{}, len(benefit.ObservationSeats))
		expectedSeatCount = len(benefit.ObservationSeats)
		result.ExpectedSeatCount = expectedSeatCount
		// Freeze membership and each unpaid period at delivery. Resolve its logical
		// boundary through today's active extensions, including later corrections.
		latestDue := ""
		for _, observation := range benefit.ObservationSeats {
			date := observation.DueDate
			if subscription, exists := subscriptionsByID[observation.SubscriptionID]; exists && observation.BaseDueDate != "" {
				if schedule, scheduleErr := subscription.BillingSchedule(); scheduleErr == nil {
					if base, parseErr := time.ParseInLocation("2006-01-02", observation.BaseDueDate, cycle.Location); parseErr == nil {
						date = cycle.FormatDate(schedule.EffectiveDue(base))
					}
				}
			}
			matchingSubscriptionIDs[observation.SubscriptionID] = struct{}{}
			dueByID[observation.SubscriptionID] = date
			lastBillByID[observation.SubscriptionID] = observation.LastBillID
			latestDue = laterDate(latestDue, date)
		}
		if observedAt, parseErr := time.ParseInLocation("2006-01-02", latestDue, cycle.Location); parseErr == nil {
			dueAt = observedAt
		}
	} else {
		// Historical records have no immutable seat list. Preserve their original
		// due-date threshold, but use the same transitive identities as grouping.
		emails := map[string]bool{normalizeCustomerIdentity(benefit.CustomerEmailSnapshot): true}
		wechats := map[string]bool{normalizeCustomerIdentity(benefit.CustomerWechatSnapshot): true}
		for changed := true; changed; {
			changed = false
			for _, subscription := range subscriptions {
				if subscription.ID != benefit.SubscriptionID && subscriptionStartedAfter(subscription, benefit.BenefitDate) {
					continue
				}
				email, wechat := normalizeCustomerIdentity(subscription.CustomerEmail), normalizeCustomerIdentity(subscription.CustomerWechat)
				_, matched := matchingSubscriptionIDs[subscription.ID]
				if matched || email != "" && emails[email] || wechat != "" && wechats[wechat] {
					if !matched {
						matchingSubscriptionIDs[subscription.ID] = struct{}{}
						changed = true
					}
					emails[email], wechats[wechat] = true, true
				}
			}
		}
		if subscription, exists := subscriptionsByID[benefit.SubscriptionID]; exists {
			for _, extension := range subscription.DueExtensions {
				if extension.CustomerBenefitID == benefit.ID {
					if schedule, scheduleErr := subscription.BillingSchedule(); scheduleErr == nil {
						if base, parseErr := time.ParseInLocation("2006-01-02", extension.BaseDueDate, cycle.Location); parseErr == nil {
							dueAt = schedule.EffectiveDue(base)
							for id := range matchingSubscriptionIDs {
								dueByID[id] = cycle.FormatDate(dueAt)
							}
						}
					}
				}
			}
		}
	}
	for subscriptionID := range matchingSubscriptionIDs {
		threshold := dueByID[subscriptionID]
		if threshold == "" {
			threshold = benefit.NextDueDateSnapshot
		}
		for _, bill := range billsBySubscription[subscriptionID] {
			if len(benefit.ObservationSeats) > 0 && bill.ID <= lastBillByID[subscriptionID] {
				continue
			}
			if bill.DueDate >= threshold {
				result.RenewedSeatCount++
				break
			}
		}
	}
	if result.RenewedSeatCount > expectedSeatCount {
		result.RenewedSeatCount = expectedSeatCount
	}
	result.RetainedSeatPercent = percentOf(
		int64(result.RenewedSeatCount),
		int64(expectedSeatCount),
	)
	if result.RenewedSeatCount >= expectedSeatCount {
		result.Status = "renewed"
		return result
	}
	if cycle.StartOfDay(now).Before(cycle.StartOfDay(dueAt).AddDate(0, 0, customerBenefitOutcomeGrace)) {
		return result
	}
	if result.RenewedSeatCount > 0 {
		result.Status = "partially_renewed"
		return result
	}
	result.Status = "not_renewed"
	return result
}

func subscriptionStartedAfter(subscription model.Subscription, date string) bool {
	startedOn := strings.TrimSpace(subscription.BoardedAt)
	if startedOn == "" && !subscription.CreatedAt.IsZero() {
		startedOn = cycle.FormatDate(subscription.CreatedAt)
	}
	return startedOn != "" && startedOn > strings.TrimSpace(date)
}

func buildPredictionReadiness(
	activeSubscriptions []model.Subscription,
	archivedSubscriptions []model.Subscription,
	bills []model.Bill,
	afterSalesCases []model.AfterSalesCase,
	benefitViews []CustomerBenefitView,
	now time.Time,
) PredictionReadiness {
	refundedBillIDs := fullyRefundedBillIDs(afterSalesCases, bills)
	billCounts := make(map[int64]int)
	allBillCounts := make(map[int64]int)
	for _, bill := range bills {
		allBillCounts[bill.SubscriptionID]++
		if _, refunded := refundedBillIDs[bill.ID]; refunded {
			continue
		}
		billCounts[bill.SubscriptionID]++
	}
	involuntaryChurn := make(map[int64]struct{})
	completedCancellation := make(map[int64]struct{})
	for _, caseItem := range afterSalesCases {
		if caseItem.Source == model.AfterSalesSourceAccountBan && caseItem.Status != model.AfterSalesStatusReassigned {
			involuntaryChurn[caseItem.SubscriptionID] = struct{}{}
		}
		if caseItem.Source == model.AfterSalesSourceCustomerCancellation &&
			caseItem.Status == model.AfterSalesStatusRefunded {
			completedCancellation[caseItem.SubscriptionID] = struct{}{}
		}
	}

	readiness := PredictionReadiness{ActiveModel: "evidence_only"}
	for _, subscription := range activeSubscriptions {
		if subscription.BusinessType != model.SubscriptionBusinessTeam || subscription.IsResale {
			continue
		}
		paidPeriods := billCounts[subscription.ID]
		if paidPeriods == 1 {
			readiness.FirstCycleSubscriptionCount++
		}
		if paidPeriods > 1 {
			readiness.RepeatSubscriptionCount++
			readiness.RenewalSuccessCount += paidPeriods - 1
		}
	}
	for _, subscription := range archivedSubscriptions {
		if subscription.BusinessType != model.SubscriptionBusinessTeam || subscription.IsResale {
			continue
		}
		paidPeriods := billCounts[subscription.ID]
		if paidPeriods > 1 {
			readiness.RepeatSubscriptionCount++
			readiness.RenewalSuccessCount += paidPeriods - 1
		}
		_, explicitCancellation := completedCancellation[subscription.ID]
		_, involuntary := involuntaryChurn[subscription.ID]
		if !involuntary && (allBillCounts[subscription.ID] > 0 || explicitCancellation) {
			readiness.ChurnOutcomeCount++
		}
	}
	readiness.RenewalOutcomeCount = readiness.RenewalSuccessCount + readiness.ChurnOutcomeCount
	allSubscriptions := append(
		append(make([]model.Subscription, 0, len(activeSubscriptions)+len(archivedSubscriptions)), activeSubscriptions...),
		archivedSubscriptions...,
	)
	readiness.RepeatCustomerCount = countRepeatCustomerGroups(allSubscriptions, billCounts)
	readiness.Lifecycle = buildCustomerLifecycle(
		allSubscriptions,
		bills,
		refundedBillIDs,
		involuntaryChurn,
		completedCancellation,
		now,
	)
	if readiness.RenewalOutcomeCount >= minimumBetaBinomialOutcomes {
		mean, low, high := betaPosteriorApproximation(
			readiness.RenewalSuccessCount,
			readiness.ChurnOutcomeCount,
		)
		readiness.ActiveModel = "beta_binomial"
		readiness.EstimatedRenewalPercent = &mean
		readiness.EstimateLowPercent = &low
		readiness.EstimateHighPercent = &high
	}

	evaluatedBenefits := 0
	for _, benefit := range benefitViews {
		if benefit.Outcome != "pending" {
			evaluatedBenefits++
		}
	}
	betaStatus := readinessStatus(readiness.RenewalOutcomeCount, minimumBetaBinomialOutcomes)
	survivalStatus := readinessStatus(readiness.RenewalOutcomeCount, minimumSurvivalOutcomes)
	survivalDetail := "need_outcomes"
	if readiness.RenewalOutcomeCount >= minimumSurvivalOutcomes &&
		readiness.ChurnOutcomeCount < minimumSurvivalChurns {
		survivalStatus = "collecting"
		survivalDetail = "need_churn_variation"
	} else if survivalStatus == "ready" {
		// The cohort is large enough to fit a survival model, but this service
		// does not execute one yet. Do not label an unimplemented model ready.
		survivalStatus = "data_ready"
		survivalDetail = "implementation_pending"
	}
	bgStatus := readinessStatus(readiness.RepeatCustomerCount, minimumBGNBDRepeatCustomers)
	bgDetail := "value_auxiliary"
	if bgStatus == "ready" {
		bgStatus = "data_ready"
		bgDetail = "implementation_pending"
	}
	upliftStatus := readinessStatus(evaluatedBenefits, minimumUpliftEvaluatedBenefits)
	upliftDetail := "need_benefit_outcomes"
	if upliftStatus == "ready" {
		upliftStatus = "needs_control"
		upliftDetail = "need_control_group"
	}
	readiness.Models = []ForecastModelReadiness{
		{
			Key:             "beta_binomial",
			Status:          betaStatus,
			CurrentSamples:  readiness.RenewalOutcomeCount,
			RequiredSamples: minimumBetaBinomialOutcomes,
			DetailCode:      "small_sample_primary",
		},
		{
			Key:             "discrete_survival",
			Status:          survivalStatus,
			CurrentSamples:  readiness.RenewalOutcomeCount,
			RequiredSamples: minimumSurvivalOutcomes,
			DetailCode:      survivalDetail,
		},
		{
			Key:             "bg_nbd",
			Status:          bgStatus,
			CurrentSamples:  readiness.RepeatCustomerCount,
			RequiredSamples: minimumBGNBDRepeatCustomers,
			DetailCode:      bgDetail,
		},
		{
			Key:             "uplift",
			Status:          upliftStatus,
			CurrentSamples:  evaluatedBenefits,
			RequiredSamples: minimumUpliftEvaluatedBenefits,
			DetailCode:      upliftDetail,
		},
	}
	return readiness
}

func buildCustomerLifecycle(
	subscriptions []model.Subscription,
	bills []model.Bill,
	fullyRefundedBillIDs map[int64]struct{},
	involuntaryChurn map[int64]struct{},
	completedCancellation map[int64]struct{},
	now time.Time,
) []CustomerLifecycleMonth {
	now = now.In(cycle.Location)
	firstMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, cycle.Location).
		AddDate(0, -(customerLifecycleMonths - 1), 0)
	months := make([]CustomerLifecycleMonth, 0, customerLifecycleMonths)
	monthIndex := make(map[string]int, customerLifecycleMonths)
	monthStarts := make([]time.Time, 0, customerLifecycleMonths)
	for index := 0; index < customerLifecycleMonths; index++ {
		monthStart := firstMonth.AddDate(0, index, 0)
		month := monthStart.Format("2006-01")
		monthIndex[month] = len(months)
		monthStarts = append(monthStarts, monthStart)
		months = append(months, CustomerLifecycleMonth{
			Month:    month,
			Outcomes: make([]CustomerLifecycleOutcome, 0),
		})
	}

	allBillsBySubscription := make(map[int64][]model.Bill)
	validBillsBySubscription := make(map[int64][]model.Bill)
	for _, bill := range bills {
		allBillsBySubscription[bill.SubscriptionID] = append(
			allBillsBySubscription[bill.SubscriptionID],
			bill,
		)
		if _, fullyRefunded := fullyRefundedBillIDs[bill.ID]; !fullyRefunded {
			validBillsBySubscription[bill.SubscriptionID] = append(
				validBillsBySubscription[bill.SubscriptionID],
				bill,
			)
		}
	}
	for subscriptionID := range validBillsBySubscription {
		sort.SliceStable(validBillsBySubscription[subscriptionID], func(left int, right int) bool {
			leftBill := validBillsBySubscription[subscriptionID][left]
			rightBill := validBillsBySubscription[subscriptionID][right]
			if leftBill.DueDate != rightBill.DueDate {
				return leftBill.DueDate < rightBill.DueDate
			}
			return leftBill.ID < rightBill.ID
		})
	}

	for _, subscription := range subscriptions {
		if subscription.BusinessType != model.SubscriptionBusinessTeam || subscription.IsResale {
			continue
		}
		_, explicitCancellation := completedCancellation[subscription.ID]
		allBills := allBillsBySubscription[subscription.ID]
		hasCustomerHistory := len(allBills) > 0 || explicitCancellation
		startedAt, ok := customerLifecycleStartedAt(subscription, allBills)
		if !ok {
			continue
		}
		if index, exists := monthIndex[startedAt.Format("2006-01")]; exists {
			months[index].NewSeatCount++
		}

		for index, monthStart := range monthStarts {
			evaluatedAt := monthStart.AddDate(0, 1, 0).Add(-time.Nanosecond)
			if evaluatedAt.After(now) {
				evaluatedAt = now
			}
			if startedAt.After(evaluatedAt) {
				continue
			}
			activeAt := subscription.ArchivedAt == nil ||
				subscription.ArchivedAt.In(cycle.Location).After(evaluatedAt)
			frozenAt := subscription.ArchivedAt != nil &&
				!subscription.ArchivedAt.In(cycle.Location).After(evaluatedAt) &&
				subscription.SeatFrozenUntil != nil &&
				subscription.SeatFrozenUntil.In(cycle.Location).After(evaluatedAt)
			if activeAt {
				months[index].ActiveSeatCount++
			}
			if activeAt || frozenAt {
				months[index].TotalSeatCount++
			}
		}

		validBills := validBillsBySubscription[subscription.ID]
		for billIndex := 1; billIndex < len(validBills); billIndex++ {
			bill := validBills[billIndex]
			outcomeDate := strings.TrimSpace(bill.DueDate)
			if !bill.PaidAt.IsZero() {
				outcomeDate = cycle.FormatDate(bill.PaidAt.In(cycle.Location))
			}
			month := monthFromDate(outcomeDate)
			if month == "" {
				outcomeDate = strings.TrimSpace(bill.DueDate)
				month = monthFromDate(outcomeDate)
			}
			if index, exists := monthIndex[month]; exists {
				months[index].RenewalSuccessCount++
				months[index].Outcomes = append(
					months[index].Outcomes,
					CustomerLifecycleOutcome{Date: outcomeDate, Kind: "renewal"},
				)
			}
		}

		if subscription.ArchivedAt == nil {
			continue
		}
		if _, involuntary := involuntaryChurn[subscription.ID]; involuntary {
			continue
		}
		if !hasCustomerHistory {
			continue
		}
		archivedDate := cycle.FormatDate(subscription.ArchivedAt.In(cycle.Location))
		if index, exists := monthIndex[monthFromDate(archivedDate)]; exists {
			months[index].NaturalChurnCount++
			months[index].Outcomes = append(
				months[index].Outcomes,
				CustomerLifecycleOutcome{Date: archivedDate, Kind: "churn"},
			)
		}
	}
	for index := range months {
		sort.SliceStable(months[index].Outcomes, func(left int, right int) bool {
			return months[index].Outcomes[left].Date < months[index].Outcomes[right].Date
		})
	}
	return months
}

func customerLifecycleStartedAt(
	subscription model.Subscription,
	bills []model.Bill,
) (time.Time, bool) {
	if boardedAt, err := time.ParseInLocation("2006-01-02", subscription.BoardedAt, cycle.Location); err == nil {
		return cycle.StartOfDay(boardedAt), true
	}
	var earliest time.Time
	for _, bill := range bills {
		billAt, err := time.ParseInLocation("2006-01-02", bill.DueDate, cycle.Location)
		if err == nil && (earliest.IsZero() || billAt.Before(earliest)) {
			earliest = billAt
		}
	}
	if !earliest.IsZero() {
		return cycle.StartOfDay(earliest), true
	}
	if !subscription.CreatedAt.IsZero() {
		return cycle.StartOfDay(subscription.CreatedAt.In(cycle.Location)), true
	}
	return time.Time{}, false
}

func countRepeatCustomerGroups(
	subscriptions []model.Subscription,
	billCounts map[int64]int,
) int {
	teamSubscriptions := make([]model.Subscription, 0, len(subscriptions))
	for _, subscription := range subscriptions {
		if subscription.BusinessType == model.SubscriptionBusinessTeam && !subscription.IsResale {
			teamSubscriptions = append(teamSubscriptions, subscription)
		}
	}
	parents := make([]int, len(teamSubscriptions))
	for index := range parents {
		parents[index] = index
	}
	var find func(int) int
	find = func(index int) int {
		if parents[index] != index {
			parents[index] = find(parents[index])
		}
		return parents[index]
	}
	union := func(left int, right int) {
		leftRoot := find(left)
		rightRoot := find(right)
		if leftRoot != rightRoot {
			parents[rightRoot] = leftRoot
		}
	}
	byEmail := make(map[string]int)
	byWechat := make(map[string]int)
	for index, subscription := range teamSubscriptions {
		if email := normalizeCustomerIdentity(subscription.CustomerEmail); email != "" {
			if previous, exists := byEmail[email]; exists {
				union(index, previous)
			} else {
				byEmail[email] = index
			}
		}
		if wechat := normalizeCustomerIdentity(subscription.CustomerWechat); wechat != "" {
			if previous, exists := byWechat[wechat]; exists {
				union(index, previous)
			} else {
				byWechat[wechat] = index
			}
		}
	}
	repeatGroups := make(map[int]struct{})
	for index, subscription := range teamSubscriptions {
		if billCounts[subscription.ID] > 1 {
			repeatGroups[find(index)] = struct{}{}
		}
	}
	return len(repeatGroups)
}

func readinessStatus(current int, required int) string {
	if current >= required {
		return "ready"
	}
	return "collecting"
}

// betaPosteriorApproximation uses Jeffreys' Beta(0.5, 0.5) prior. The interval
// is a bounded normal approximation to the posterior and is only exposed after
// the minimum sample gate, avoiding false precision from the first few cycles.
func betaPosteriorApproximation(successes int, failures int) (int, int, int) {
	alpha := float64(successes) + 0.5
	beta := float64(failures) + 0.5
	mean := alpha / (alpha + beta)
	variance := alpha * beta / (math.Pow(alpha+beta, 2) * (alpha + beta + 1))
	margin := 1.96 * math.Sqrt(variance)
	low := math.Max(0, mean-margin)
	high := math.Min(1, mean+margin)
	return int(math.Round(mean * 100)), int(math.Round(low * 100)), int(math.Round(high * 100))
}

func (service *SubscriptionService) RecordCustomerBenefits(
	input RecordCustomerBenefitsInput,
) (int, error) {
	service.dueNotificationMu.Lock()
	defer service.dueNotificationMu.Unlock()
	requestedBenefitType := strings.TrimSpace(input.BenefitType)
	for _, subscriptionID := range input.SubscriptionIDs {
		if subscriptionID <= 0 {
			return 0, fmt.Errorf("包含无效的订阅 ID")
		}
	}
	subscriptionIDs := uniquePositiveIDs(input.SubscriptionIDs)
	if requestedBenefitType == model.CustomerBenefitTypeExtension && len(subscriptionIDs) != len(input.SubscriptionIDs) {
		return 0, fmt.Errorf("延期订阅列表包含重复项，请刷新后重试")
	}
	if len(subscriptionIDs) == 0 {
		return 0, fmt.Errorf("请至少选择一位客户")
	}
	if len(subscriptionIDs) > maximumBenefitSelection {
		return 0, fmt.Errorf("单次最多登记 %d 位客户", maximumBenefitSelection)
	}
	benefitType, validBenefitType := canonicalCustomerBenefitType(requestedBenefitType)
	if !validBenefitType {
		return 0, fmt.Errorf("福利分类无效")
	}
	legacyBenefitType := requestedBenefitType != model.CustomerBenefitTypeExtension &&
		requestedBenefitType != model.CustomerBenefitTypePriceDiscount
	benefitName := strings.TrimSpace(input.BenefitName)
	if strings.HasPrefix(benefitName, "goals.care.defaultBenefitName.") {
		return 0, fmt.Errorf("页面已更新，请刷新后重试")
	}
	var priceDiscountCents int64
	schedulePriceDiscount := false
	extensionUntil := strings.TrimSpace(input.ExtensionUntil)
	var extensionUntilDate time.Time
	if extensionUntil != "" {
		if benefitType != model.CustomerBenefitTypeExtension || input.ExtensionDays != 0 {
			return 0, fmt.Errorf("延期至日期仅适用于延期福利，且不能与延期天数同时填写")
		}
		var parseErr error
		extensionUntilDate, parseErr = time.ParseInLocation("2006-01-02", extensionUntil, cycle.Location)
		if parseErr != nil || cycle.FormatDate(extensionUntilDate) != extensionUntil {
			return 0, fmt.Errorf("延期至日期无效，请选择有效的收租日期")
		}
	}
	applyExtension := benefitType == model.CustomerBenefitTypeExtension && (input.ExtensionDays > 0 || extensionUntil != "")
	if benefitType == model.CustomerBenefitTypeExtension {
		if extensionUntil != "" {
			benefitName = fmt.Sprintf("赠送延期至 %s", extensionUntil)
		} else if legacyBenefitType && input.ExtensionDays == 0 && benefitName != "" {
			// Historical clients only supplied a free-form name. Keep their legacy
			// record-only behavior while current extension requests require days.
		} else if input.ExtensionDays < 1 || input.ExtensionDays > maximumBenefitExtensionDays {
			return 0, fmt.Errorf("延期天数必须是 1-%d 之间的整数", maximumBenefitExtensionDays)
		} else {
			benefitName = fmt.Sprintf("赠送延期 %d 天", input.ExtensionDays)
		}
	} else {
		if legacyBenefitType && strings.TrimSpace(input.PriceDiscountYuan) == "" && benefitName != "" {
			// The legacy price-increase thank-you type was an immutable care note,
			// not a future-price schedule. Preserve that contract for old clients.
		} else if parsedDiscountCents, parseErr := cycle.ParseYuanToCents(input.PriceDiscountYuan); parseErr != nil || parsedDiscountCents <= 0 {
			return 0, fmt.Errorf("每期优惠金额必须大于 0，且最多两位小数")
		} else {
			priceDiscountCents = parsedDiscountCents
			schedulePriceDiscount = true
		}
	}
	operationKey := strings.TrimSpace(input.OperationKey)
	if operationKey != "" && !validCustomerBenefitOperationKey(operationKey) ||
		(schedulePriceDiscount || applyExtension) && operationKey == "" {
		return 0, fmt.Errorf("操作标识无效，请刷新后重试")
	}
	extensionExpectations := make([]db.DueExtensionExpectation, 0, len(subscriptionIDs))
	if applyExtension {
		validatedExpectations, validationErr := service.validateExtensionReviewSnapshots(
			subscriptionIDs,
			input.ExtensionReviewSnapshots,
		)
		if validationErr != nil {
			return 0, validationErr
		}
		extensionExpectations = validatedExpectations
	}
	if benefitName == "" && !schedulePriceDiscount {
		return 0, fmt.Errorf("请填写福利名称")
	}
	if len([]rune(benefitName)) > maximumBenefitNameRunes {
		return 0, fmt.Errorf("福利名称不能超过 %d 个字符", maximumBenefitNameRunes)
	}
	note := strings.TrimSpace(input.Note)
	if len([]rune(note)) > maximumBenefitNoteRunes {
		return 0, fmt.Errorf("备注不能超过 %d 个字符", maximumBenefitNoteRunes)
	}
	actualCostCents, err := parseOptionalNonNegativeYuan(input.ActualCostYuan)
	if err != nil || actualCostCents > maximumBenefitAmountCents {
		return 0, fmt.Errorf("单人实际成本无效")
	}
	perceivedValueCents, err := parseOptionalNonNegativeYuan(input.PerceivedValueYuan)
	if err != nil || perceivedValueCents > maximumBenefitAmountCents {
		return 0, fmt.Errorf("单人感知价值无效")
	}
	benefitDate := strings.TrimSpace(input.BenefitDate)
	benefitAt, err := time.ParseInLocation("2006-01-02", benefitDate, cycle.Location)
	if err != nil || cycle.StartOfDay(benefitAt).After(cycle.StartOfDay(service.now())) {
		return 0, fmt.Errorf("发放日期无效，不能晚于今天")
	}
	operationBatchID := ""
	if operationKey != "" {
		operationBatchID = "benefit-operation-v1:" + operationKey
		alreadyRecorded, lookupErr := service.Store.HasCustomerBenefitBatchOverlap(
			operationBatchID,
			subscriptionIDs,
		)
		if lookupErr != nil {
			return 0, lookupErr
		}
		if alreadyRecorded {
			return 0, fmt.Errorf("该福利操作已登记，请勿重复提交")
		}
	}

	pricingCandidates, err := service.buildPricingCandidates(nil, 0)
	if err != nil {
		return 0, err
	}
	care, err := service.buildCustomerCare(pricingCandidates)
	if err != nil {
		return 0, err
	}
	candidatesByID := make(map[int64]CustomerBenefitCandidate, len(care.Candidates))
	for _, candidate := range care.Candidates {
		candidatesByID[candidate.SubscriptionID] = candidate
		for _, subscriptionID := range candidate.SubscriptionIDs {
			candidatesByID[subscriptionID] = candidate
		}
	}

	createdAt := service.now().UTC()
	bills, err := service.Store.ListBills()
	if err != nil {
		return 0, err
	}
	lastBillBySubscription := make(map[int64]int64)
	for _, bill := range bills {
		lastBillBySubscription[bill.SubscriptionID] = maxInt64(lastBillBySubscription[bill.SubscriptionID], bill.ID)
	}
	batchID := fmt.Sprintf("care-%d", createdAt.UnixNano())
	if operationBatchID != "" {
		batchID = operationBatchID
	}
	records := make([]model.CustomerBenefit, 0, len(subscriptionIDs))
	notificationSubscriptions := make([]model.Subscription, 0, len(subscriptionIDs))
	nextPriceUpdates := make([]model.Subscription, 0, len(subscriptionIDs))
	for index, subscriptionID := range subscriptionIDs {
		candidate, exists := candidatesByID[subscriptionID]
		if !exists || !candidate.Selectable {
			return 0, fmt.Errorf("所选客户状态已变化，请刷新后重试")
		}
		subscription, getErr := service.Store.GetSubscription(subscriptionID)
		if getErr != nil {
			return 0, fmt.Errorf("所选客户状态已变化，请刷新后重试")
		}
		notificationSubscriptions = append(notificationSubscriptions, subscription)
		recordBenefitName := benefitName
		recordExtensionDays := input.ExtensionDays
		if extensionUntil != "" {
			previous, _ := time.ParseInLocation("2006-01-02", extensionExpectations[index].PreviousEffectiveDueDate, cycle.Location)
			recordExtensionDays = int(extensionUntilDate.Sub(previous) / (24 * time.Hour))
			if recordExtensionDays < 1 || recordExtensionDays > maximumBenefitExtensionDays {
				return 0, fmt.Errorf("延期至日期必须晚于每个所选订阅的当前收租日期，且每个订阅最多延期 %d 天", maximumBenefitExtensionDays)
			}
			recordBenefitName = fmt.Sprintf("赠送延期至 %s（%d 天）", extensionUntil, recordExtensionDays)
		}
		priceBeforeCents := int64(0)
		priceAfterCents := int64(0)
		if schedulePriceDiscount {
			if isOneMonthRental(subscription) {
				return 0, fmt.Errorf("单月短租没有续租账期，仅支持赠送延期福利")
			}
			if priceDiscountCents >= subscription.PricePerPersonCents {
				return 0, fmt.Errorf("每期优惠金额必须小于每个所选订阅的当前价格")
			}
			nextPriceCents := subscription.PricePerPersonCents - priceDiscountCents
			priceBeforeCents = subscription.PricePerPersonCents
			priceAfterCents = nextPriceCents
			updated := subscription
			updated.NextPriceCents = &nextPriceCents
			if configureErr := service.configureNextPrice(subscription, &updated, false); configureErr != nil {
				return 0, configureErr
			}
			recordBenefitName = fmt.Sprintf(
				"续费每期降价 ¥%s（¥%s → ¥%s）",
				cycle.FormatCents(priceDiscountCents),
				cycle.FormatCents(subscription.PricePerPersonCents),
				cycle.FormatCents(nextPriceCents),
			)
			nextPriceUpdates = append(nextPriceUpdates, updated)
		}
		if len([]rune(recordBenefitName)) > maximumBenefitNameRunes {
			return 0, fmt.Errorf("福利名称不能超过 %d 个字符", maximumBenefitNameRunes)
		}
		outcomeDueDate := candidate.NextDueDate
		observations := make([]model.CustomerBenefitObservation, 0, len(candidate.SubscriptionIDs))
		for _, review := range candidate.ExtensionReviewSnapshots {
			memberID := review.SubscriptionID
			member, getErr := service.Store.GetSubscription(memberID)
			if getErr != nil {
				return 0, getErr
			}
			schedule, scheduleErr := member.BillingSchedule()
			if scheduleErr != nil {
				return 0, scheduleErr
			}
			baseDate, baseErr := schedule.BaseDueDate(review.ExpectedDueDate)
			if baseErr != nil {
				return 0, baseErr
			}
			observations = append(observations, model.CustomerBenefitObservation{SubscriptionID: memberID, DueDate: review.ExpectedDueDate, BaseDueDate: baseDate, LastBillID: lastBillBySubscription[memberID]})
			outcomeDueDate = laterDate(outcomeDueDate, review.ExpectedDueDate)
		}
		records = append(records, model.CustomerBenefit{
			ObservationSeats:          observations,
			ExtensionDays:             recordExtensionDays,
			BatchID:                   batchID,
			SubscriptionID:            subscriptionID,
			BenefitType:               benefitType,
			BenefitName:               recordBenefitName,
			ActualCostCents:           actualCostCents,
			PerceivedValueCents:       perceivedValueCents,
			BenefitDate:               benefitDate,
			NextDueDateSnapshot:       outcomeDueDate,
			CustomerEmailSnapshot:     candidate.CustomerEmail,
			CustomerWechatSnapshot:    candidate.CustomerWechat,
			CustomerTierSnapshot:      candidate.CustomerTier,
			CustomerGroupSizeSnapshot: candidate.SeatCount,
			CurrentPriceCentsSnapshot: subscription.PricePerPersonCents,
			RenewalCountSnapshot:      candidate.RenewalCount,
			PriceBeforeCents:          priceBeforeCents,
			PriceAfterCents:           priceAfterCents,
			RecommendationCode:        candidate.ReasonCode,
			Note:                      note,
			CreatedAt:                 createdAt,
		})
	}
	emails := service.benefitEmailBatch(func() []benefitEmail {
		if !applyExtension && !schedulePriceDiscount {
			return nil
		}
		messages := make([]benefitEmail, 0, len(records))
		for index, record := range records {
			previousDueDate := ""
			if applyExtension {
				previousDueDate = extensionExpectations[index].PreviousEffectiveDueDate
			}
			messages = append(messages, customerBenefitEmail(record, notificationSubscriptions[index], previousDueDate))
		}
		return messages
	})
	var persistErr error
	if schedulePriceDiscount {
		persistErr = service.Store.CreateCustomerBenefitsAndUpdateSubscriptionNextPricesWithEmails(
			records,
			nextPriceUpdates,
			service.now(),
			emails,
			cycle.FormatDate(service.now()),
		)
	} else if applyExtension {
		persistErr = service.Store.CreateCustomerBenefitsAndExtendDueDates(records, extensionExpectations, service.now(), emails)
	} else {
		persistErr = service.Store.CreateCustomerBenefits(records, emails)
	}
	if persistErr != nil {
		switch {
		case errors.Is(persistErr, db.ErrCustomerBenefitAlreadyRecorded):
			return 0, fmt.Errorf("这份福利已登记，请勿重复提交: %w", db.ErrCustomerBenefitAlreadyRecorded)
		case errors.Is(persistErr, sql.ErrNoRows), errors.Is(persistErr, db.ErrSubscriptionStateChanged):
			return 0, fmt.Errorf("所选客户状态已变化，请刷新后重试: %w", db.ErrSubscriptionStateChanged)
		default:
			return 0, persistErr
		}
	}
	return len(records), nil
}

func (service *SubscriptionService) validateExtensionReviewSnapshots(
	subscriptionIDs []int64,
	snapshots []ExtensionReviewSnapshot,
) ([]db.DueExtensionExpectation, error) {
	if len(snapshots) != len(subscriptionIDs) {
		return nil, fmt.Errorf("延期审核快照与所选订阅不一致，请刷新后重试")
	}
	selected := make(map[int64]struct{}, len(subscriptionIDs))
	for _, subscriptionID := range subscriptionIDs {
		selected[subscriptionID] = struct{}{}
	}
	expectationsByID := make(map[int64]db.DueExtensionExpectation, len(snapshots))
	for _, snapshot := range snapshots {
		if snapshot.SubscriptionID <= 0 {
			return nil, fmt.Errorf("延期审核快照包含无效的订阅 ID，请刷新后重试")
		}
		if _, exists := selected[snapshot.SubscriptionID]; !exists {
			return nil, fmt.Errorf("延期审核快照与所选订阅不一致，请刷新后重试")
		}
		if _, duplicate := expectationsByID[snapshot.SubscriptionID]; duplicate {
			return nil, fmt.Errorf("延期审核快照包含重复项，请刷新后重试")
		}
		expectedUpdatedAt := strings.TrimSpace(snapshot.ExpectedUpdatedAt)
		updatedAt, err := time.Parse(time.RFC3339Nano, expectedUpdatedAt)
		if err != nil || updatedAt.IsZero() {
			return nil, fmt.Errorf("延期审核快照的订阅版本无效，请刷新后重试")
		}
		expectedDueDate := strings.TrimSpace(snapshot.ExpectedDueDate)
		parsedDueDate, err := time.ParseInLocation("2006-01-02", expectedDueDate, cycle.Location)
		if err != nil || cycle.FormatDate(parsedDueDate) != expectedDueDate {
			return nil, fmt.Errorf("延期审核快照的账期无效，请刷新后重试")
		}
		expectationsByID[snapshot.SubscriptionID] = db.DueExtensionExpectation{
			SubscriptionID:           snapshot.SubscriptionID,
			UpdatedAt:                updatedAt,
			PreviousEffectiveDueDate: expectedDueDate,
		}
	}

	bills, err := service.Store.ListBills()
	if err != nil {
		return nil, err
	}
	paidDatesBySubscriptionID := make(map[int64][]string)
	for _, bill := range bills {
		paidDatesBySubscriptionID[bill.SubscriptionID] = append(
			paidDatesBySubscriptionID[bill.SubscriptionID],
			bill.DueDate,
		)
	}
	expectations := make([]db.DueExtensionExpectation, 0, len(subscriptionIDs))
	for _, subscriptionID := range subscriptionIDs {
		expectation, exists := expectationsByID[subscriptionID]
		if !exists {
			return nil, fmt.Errorf("延期审核快照与所选订阅不一致，请刷新后重试")
		}
		subscription, err := service.Store.GetSubscription(subscriptionID)
		if err != nil || !subscription.UpdatedAt.Equal(expectation.UpdatedAt) {
			return nil, fmt.Errorf("所选客户账期已变化，请刷新后重试: %w", db.ErrSubscriptionStateChanged)
		}
		view, err := service.buildViewWithPaidDueDates(subscription, service.now(), "", paidDatesBySubscriptionID[subscriptionID], nil)
		if err != nil {
			return nil, err
		}
		if view.NextDueDate != expectation.PreviousEffectiveDueDate {
			return nil, fmt.Errorf("所选客户账期已变化，请刷新后重试: %w", db.ErrSubscriptionStateChanged)
		}
		expectations = append(expectations, expectation)
	}
	return expectations, nil
}

// ApplyCustomerBenefitExtension repairs only the explicitly approved historical
// record. It requires a known target/date and never guesses days from a name.
func (service *SubscriptionService) ApplyCustomerBenefitExtension(benefitID, subscriptionID int64, days int, expectedDueDate string) (model.SubscriptionDueExtension, bool, error) {
	return service.Store.ApplyCustomerBenefitExtension(benefitID, subscriptionID, days, expectedDueDate, service.now())
}

type ReviseCustomerBenefitExtensionInput struct {
	BenefitID     int64
	ExtensionDays int
	Reason        string
	OperationKey  string
}

func (service *SubscriptionService) ReviseCustomerBenefitExtension(input ReviseCustomerBenefitExtensionInput) (db.ReviseDueExtensionResult, error) {
	service.dueNotificationMu.Lock()
	defer service.dueNotificationMu.Unlock()

	if input.BenefitID <= 0 {
		return db.ReviseDueExtensionResult{}, fmt.Errorf("延期福利 ID 无效")
	}
	if input.ExtensionDays < 0 || input.ExtensionDays > maximumBenefitExtensionDays {
		return db.ReviseDueExtensionResult{}, fmt.Errorf("延期天数必须是 1-%d 之间的整数", maximumBenefitExtensionDays)
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		return db.ReviseDueExtensionResult{}, fmt.Errorf("请填写修改或撤回原因")
	}
	if len([]rune(reason)) > maximumBenefitNoteRunes {
		return db.ReviseDueExtensionResult{}, fmt.Errorf("原因不能超过 %d 个字符", maximumBenefitNoteRunes)
	}
	operationKey := strings.TrimSpace(input.OperationKey)
	if !validCustomerBenefitOperationKey(operationKey) {
		return db.ReviseDueExtensionResult{}, fmt.Errorf("操作标识无效，请刷新后重试")
	}
	benefitTemplate, benefitTemplateErr := service.GetCustomerBenefitEmailTemplate()
	result, err := service.Store.ReviseCustomerBenefitExtension(db.ReviseDueExtensionInput{
		BenefitID: input.BenefitID, ExtensionDays: input.ExtensionDays,
		Reason: reason, OperationKey: operationKey,
		Emails: func(result db.ReviseDueExtensionResult) db.BusinessEmailBatch {
			return service.extensionRevisionEmailBatch(input, result, benefitTemplate, benefitTemplateErr)
		},
	}, service.now())
	return result, err
}

func validCustomerBenefitOperationKey(value string) bool {
	if len(value) < minimumBenefitOperationKeyLen || len(value) > maximumBenefitOperationKeyLen {
		return false
	}
	for index, character := range value {
		if character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' ||
			(index > 0 && (character == '-' || character == '_')) {
			continue
		}
		return false
	}
	return true
}

func parseOptionalNonNegativeYuan(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	value, err := cycle.ParseYuanToCents(raw)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("invalid non-negative amount")
	}
	return value, nil
}

func canonicalCustomerBenefitType(value string) (string, bool) {
	switch value {
	case model.CustomerBenefitTypeExtension:
		return model.CustomerBenefitTypeExtension, true
	case model.CustomerBenefitTypePriceDiscount:
		return model.CustomerBenefitTypePriceDiscount, true
	case model.CustomerBenefitTypeRenewalMilestone,
		model.CustomerBenefitTypeLoyaltyCare,
		model.CustomerBenefitTypeServiceRecovery,
		model.CustomerBenefitTypeManual:
		return model.CustomerBenefitTypeExtension, true
	case model.CustomerBenefitTypePriceIncrease:
		return model.CustomerBenefitTypePriceDiscount, true
	default:
		return "", false
	}
}

func uniquePositiveIDs(values []int64) []int64 {
	seen := make(map[int64]struct{}, len(values))
	unique := make([]int64, 0, len(values))
	for _, value := range values {
		if value <= 0 {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}
