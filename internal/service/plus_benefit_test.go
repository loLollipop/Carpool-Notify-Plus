package service

import (
	"errors"
	"testing"
	"time"

	"carpool-notify/internal/cycle"
	"carpool-notify/internal/db"
	"carpool-notify/internal/model"
	"carpool-notify/internal/notify"
)

func plusBenefitService(t *testing.T, expression string, paid bool) (*SubscriptionService, int64) {
	t.Helper()
	svc := openGoalTestService(t)
	svc.Notify = notify.Registry{SMTP: &businessEmailRecorder{}}
	svc.Clock = func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, cycle.Location) }
	input := CreateInput{Name: "Plus welfare customer", BusinessType: model.SubscriptionBusinessPlus,
		CustomerEmail: "rental@example.test", CustomerWechat: "wx-rental", BoardedAt: "2026-12-01",
		CronExpr: expression, PriceYuan: "100", CostYuan: "20"}
	var id int64
	var err error
	if paid {
		id, err = svc.CreateWithInitialBill(input)
	} else {
		id, err = svc.Create(input)
	}
	if err != nil {
		t.Fatal(err)
	}
	return svc, id
}

func assertPlusBenefitDue(t *testing.T, svc *SubscriptionService, id int64, want string) {
	t.Helper()
	views, err := svc.ListView()
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range views {
		if view.Subscription.ID == id {
			if view.NextDueDate != want {
				t.Fatalf("Plus due = %s, want %s", view.NextDueDate, want)
			}
			return
		}
	}
	t.Fatal("Plus view missing")
}

func TestPlusBenefitsExtendAndReviseWithoutChangingBillsOrEmailingRentalAccount(t *testing.T) {
	for _, expression := range []string{"interval:30d", cycle.OneMonthRentalExpression} {
		for _, paid := range []bool{true, false} {
			t.Run(expression+map[bool]string{true: "/paid", false: "/unpaid"}[paid], func(t *testing.T) {
				svc, id := plusBenefitService(t, expression, paid)
				initialBills, _ := svc.Store.ListBills()
				before := extensionReviewSnapshots(t, svc, []int64{id})[0].ExpectedDueDate
				input := extensionInput(t, svc, []int64{id}, "2026-12-14", 7, "plus-benefit-extension")
				if count, err := svc.RecordCustomerBenefits(input); err != nil || count != 1 {
					t.Fatalf("grant Plus extension = %d, %v", count, err)
				}
				beforeAt, _ := time.ParseInLocation("2006-01-02", before, cycle.Location)
				assertPlusBenefitDue(t, svc, id, cycle.FormatDate(beforeAt.AddDate(0, 0, 7)))
				benefit := activeExtensionBenefit(t, svc)
				if _, err := svc.RecordCustomerBenefits(input); err == nil {
					t.Fatal("replayed extension accepted")
				}
				care, err := svc.buildCustomerCare(nil)
				if err != nil || len(care.Candidates) != 1 || !care.History[0].ExtensionRevisable {
					t.Fatalf("Plus care/history missing: %#v, %v", care, err)
				}
				revised, err := svc.ReviseCustomerBenefitExtension(ReviseCustomerBenefitExtensionInput{
					BenefitID: benefit.ID, ExtensionDays: 3, Reason: "adjust gift", OperationKey: "plus-benefit-edit-extension"})
				if err != nil {
					t.Fatal(err)
				}
				assertPlusBenefitDue(t, svc, id, cycle.FormatDate(beforeAt.AddDate(0, 0, 3)))
				if _, err := svc.ReviseCustomerBenefitExtension(ReviseCustomerBenefitExtensionInput{
					BenefitID: revised.ReplacementBenefitID, Reason: "revoke gift", OperationKey: "plus-benefit-revoke-extension"}); err != nil {
					t.Fatal(err)
				}
				assertPlusBenefitDue(t, svc, id, before)
				bills, _ := svc.Store.ListBills()
				if len(bills) != len(initialBills) {
					t.Fatalf("gift changed bills: %d -> %d", len(initialBills), len(bills))
				}
				pending, err := svc.Store.PendingBusinessEmails(svc.now(), 100)
				if err != nil || len(pending) != 0 {
					t.Fatalf("Plus rental account must not receive benefit emails: %#v, %v", pending, err)
				}
			})
		}
	}
}

func TestPlusBenefitCalendarDiscountAndPayment(t *testing.T) {
	svc, id := plusBenefitService(t, "interval:30d", true)
	input := extensionInput(t, svc, []int64{id}, "2026-12-14", 0, "plus-benefit-calendar")
	input.ExtensionUntil = "2027-01-07"
	if _, err := svc.RecordCustomerBenefits(input); err != nil {
		t.Fatal(err)
	}
	assertPlusBenefitDue(t, svc, id, "2027-01-07")
	if _, err := svc.RecordCustomerBenefits(RecordCustomerBenefitsInput{SubscriptionIDs: []int64{id},
		BenefitType: model.CustomerBenefitTypePriceDiscount, PriceDiscountYuan: "10", BenefitDate: "2026-12-14",
		OperationKey: "plus-benefit-discount"}); err != nil {
		t.Fatal(err)
	}
	subscription, _ := svc.Store.GetSubscription(id)
	if subscription.NextPriceCents == nil || *subscription.NextPriceCents != 9000 || subscription.NextPriceEffectiveDueDate != "2027-01-07" {
		t.Fatalf("Plus discount = %#v", subscription)
	}
	if err := svc.SetDuePaid(id, "2027-01-07", true); err != nil {
		t.Fatal(err)
	}
	assertPlusBenefitDue(t, svc, id, "2027-02-06")
	subscription, _ = svc.Store.GetSubscription(id)
	if subscription.PricePerPersonCents != 9000 || subscription.CostCents != 2000 {
		t.Fatalf("paid Plus discount lost price/cost: %#v", subscription)
	}
}

func TestOneMonthPlusGiftKeepsExtendedEndWhenOverdue(t *testing.T) {
	svc, id := plusBenefitService(t, cycle.OneMonthRentalExpression, true)
	svc.Clock = func() time.Time { return time.Date(2027, 2, 14, 12, 0, 0, 0, cycle.Location) }
	input := extensionInput(t, svc, []int64{id}, "2027-02-14", 50, "plus-one-month-overdue-gift")
	if _, err := svc.RecordCustomerBenefits(input); err != nil {
		t.Fatal(err)
	}
	assertPlusBenefitDue(t, svc, id, "2027-02-19")
	if err := svc.CompleteOneMonthRental(id); err == nil {
		t.Fatal("short rental completed before extended end")
	}
	if err := svc.SetDuePaid(id, "2027-02-19", true); err == nil {
		t.Fatal("short rental gained a renewal period")
	}
	if _, err := svc.RecordCustomerBenefits(RecordCustomerBenefitsInput{SubscriptionIDs: []int64{id},
		BenefitType: model.CustomerBenefitTypePriceDiscount, PriceDiscountYuan: "10", BenefitDate: "2027-02-14",
		OperationKey: "plus-short-discount-rejected"}); err == nil {
		t.Fatal("short rental accepted a next-cycle discount")
	}
	svc.Clock = func() time.Time { return time.Date(2027, 2, 19, 12, 0, 0, 0, cycle.Location) }
	if err := svc.CompleteOneMonthRental(id); err != nil {
		t.Fatalf("short rental cannot complete at extended end: %v", err)
	}
}

func TestPlusDiscountTracksExtensionChanges(t *testing.T) {
	svc, id := plusBenefitService(t, "interval:30d", true)
	if _, err := svc.RecordCustomerBenefits(RecordCustomerBenefitsInput{SubscriptionIDs: []int64{id},
		BenefitType: model.CustomerBenefitTypePriceDiscount, PriceDiscountYuan: "10", BenefitDate: "2026-12-14",
		OperationKey: "plus-discount-before-extension"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordCustomerBenefits(extensionInput(t, svc, []int64{id}, "2026-12-14", 7, "plus-extension-after-discount")); err != nil {
		t.Fatal(err)
	}
	benefit := activeExtensionBenefit(t, svc)
	for index, days := range []int{3, 0} {
		result, err := svc.ReviseCustomerBenefitExtension(ReviseCustomerBenefitExtensionInput{
			BenefitID: benefit.ID, ExtensionDays: days, Reason: "adjust gift", OperationKey: []string{"plus-adjust-discount-extension", "plus-revoke-discount-extension"}[index]})
		if err != nil {
			t.Fatal(err)
		}
		subscription, _ := svc.Store.GetSubscription(id)
		want := cycle.FormatDate(time.Date(2026, 12, 31, 0, 0, 0, 0, cycle.Location).AddDate(0, 0, days))
		if subscription.NextPriceEffectiveDueDate != want {
			t.Fatalf("discount date = %s, want %s", subscription.NextPriceEffectiveDueDate, want)
		}
		benefit.ID = result.ReplacementBenefitID
	}
	benefits, _ := svc.Store.ListCustomerBenefits()
	if len(benefits) != 3 {
		t.Fatalf("discount or revision duplicated benefits: %#v", benefits)
	}
}

func TestPlusGiftDoesNotAffectTeamCustomerOrMarketCandidates(t *testing.T) {
	svc, id := plusBenefitService(t, "interval:30d", true)
	teamIDs := createCustomerCareTestSubscriptions(t, svc, "rental@example.test", "wx-rental", 1)
	if _, err := svc.RecordCustomerBenefits(extensionInput(t, svc, []int64{id}, "2026-12-14", 7, "plus-isolated-benefit")); err != nil {
		t.Fatal(err)
	}
	pricing, err := svc.buildPricingCandidates(nil, 0)
	if err != nil || len(pricing) != 1 || pricing[0].SubscriptionID != teamIDs[0] {
		t.Fatalf("Plus entered Team pricing: %#v, %v", pricing, err)
	}
	care, err := svc.buildCustomerCare(pricing)
	if err != nil || len(care.Candidates) != 2 {
		t.Fatalf("care = %#v, %v", care, err)
	}
	for _, candidate := range care.Candidates {
		if candidate.SubscriptionID == teamIDs[0] && candidate.LastBenefitDate != "" {
			t.Fatal("Plus gift affected Team care history")
		}
	}
}

func TestPlusExtensionRejectsStalePayment(t *testing.T) {
	svc, id := plusBenefitService(t, "interval:30d", true)
	input := extensionInput(t, svc, []int64{id}, "2026-12-14", 7, "plus-stale-extension")
	if err := svc.SetDuePaid(id, "2026-12-31", true); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RecordCustomerBenefits(input); !errors.Is(err, db.ErrSubscriptionStateChanged) {
		t.Fatalf("stale Plus grant = %v", err)
	}
}
