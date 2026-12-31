package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"carpool-notify/internal/config"
	"carpool-notify/internal/cycle"
	"carpool-notify/internal/notify"
	"carpool-notify/internal/service"
)

func TestRenderMessageAmountDueUsesSubscriptionPrice(t *testing.T) {
	subscriptionService := openTestService(t)
	subscriptionService.Clock = func() time.Time {
		return time.Date(2026, time.July, 10, 12, 0, 0, 0, cycle.Location)
	}
	accountID, err := subscriptionService.CreateAccount(service.CreateAccountInput{
		Name:      "owner@example.com",
		Email:     "owner@example.com",
		CostYuan:  "5.00",
		SeatCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	subscriptionID, err := subscriptionService.Create(service.CreateInput{
		Name:             "custom price customer",
		PriceYuan:        "42.50",
		CronExpr:         "interval:30d",
		NotifyOffsetsRaw: "0",
		AccountID:        accountID,
		BoardedAt:        "2026-07-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := subscriptionService.SaveNotifyTemplate("due={{.AmountDue}} / price={{.PricePerPerson}}"); err != nil {
		t.Fatal(err)
	}
	subscription, err := subscriptionService.Get(subscriptionID)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := subscriptionService.RenderMessage(subscription)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rendered, "due=42.50") || !strings.Contains(rendered, "price=42.50") {
		t.Fatalf("rendered template = %q, want subscription price 42.50", rendered)
	}
	if strings.Contains(rendered, "5.00") {
		t.Fatalf("rendered template = %q, should not use account cost", rendered)
	}
}

func TestRenderMessageNamePrefersCustomerEmail(t *testing.T) {
	subscriptionService := openTestService(t)
	accountID, err := subscriptionService.CreateAccount(service.CreateAccountInput{
		Name:      "owner@example.com",
		Email:     "owner@example.com",
		SeatCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	subscriptionID, err := subscriptionService.Create(service.CreateInput{
		Name:             "owner@example.com-1",
		PriceYuan:        "42.50",
		CronExpr:         "interval:30d",
		NotifyOffsetsRaw: "0",
		CustomerEmail:    "customer@example.com",
		CustomerWechat:   "wx-customer",
		AccountID:        accountID,
		BoardedAt:        "2026-07-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := subscriptionService.SaveNotifyTemplate(
		"name={{.Name}} / original={{.SubscriptionName}} / customer={{.CustomerEmail}} / account={{.AccountName}} / seat={{.SeatName}}",
	); err != nil {
		t.Fatal(err)
	}
	subscription, err := subscriptionService.Get(subscriptionID)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := subscriptionService.RenderMessage(subscription)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"name=customer@example.com",
		"original=owner@example.com-1",
		"customer=customer@example.com",
		"account=owner@example.com",
		"seat=车位1",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered template = %q, missing %q", rendered, want)
		}
	}
}

func TestRenderCustomerEmailIncludesDueInText(t *testing.T) {
	subscriptionService := openTestService(t)
	subscriptionService.Clock = func() time.Time {
		return time.Date(2026, time.July, 12, 10, 0, 0, 0, cycle.Location)
	}
	accountID, err := subscriptionService.CreateAccount(service.CreateAccountInput{
		Name:      "owner@example.com",
		Email:     "owner@example.com",
		SeatCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	subscriptionID, err := subscriptionService.Create(service.CreateInput{
		Name:             "due text customer",
		PriceYuan:        "42.50",
		CronExpr:         "0 0 15 * *",
		NotifyOffsetsRaw: "3",
		CustomerEmail:    "customer@example.com",
		AccountID:        accountID,
		BoardedAt:        "2000-01-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := subscriptionService.SaveCustomerEmailTemplate("{{.DueInText}} / {{.DaysUntilDue}} / {{.NextDueDate}}"); err != nil {
		t.Fatal(err)
	}
	subscription, err := subscriptionService.Get(subscriptionID)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := subscriptionService.RenderCustomerEmail(subscription)
	if err != nil {
		t.Fatal(err)
	}
	if rendered != "还有 3 天到期 / 3 / 2026-07-15" {
		t.Fatalf("rendered template = %q", rendered)
	}
}

func TestManualCustomerEmailKeepsOverdueBillingPeriod(t *testing.T) {
	for _, tc := range []struct {
		name          string
		effectiveDate string
		wantBody      string
		wantSubject   string
	}{
		{"regular", "", "到期日期：2026-12-30（已过期 1 天）\n本期应收：¥100.00", "拼车续费提醒"},
		{"later price change", "2027-01-29", "到期日期：2026-12-30（已过期 1 天）\n本期应收：¥100.00", "拼车续费提醒"},
		{"price change already effective", "2026-12-30", "生效日期：2026-12-30（已过期 1 天）\n调整后每期价格：¥110.00", "价格调整通知"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := openTestService(t)
			svc.Clock = func() time.Time {
				return time.Date(2026, time.December, 31, 12, 0, 0, 0, cycle.Location)
			}
			_, seats := createTestAccountWithSeats(t, svc, "reminder account", "seat1")
			id, err := svc.CreateWithInitialBill(service.CreateInput{
				Name: "reminder customer", SeatID: seats[0], CustomerEmail: "customer@example.test",
				PriceYuan: "100.00", CronExpr: "interval:30d", BoardedAt: "2026-11-30",
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.effectiveDate != "" {
				subscription, err := svc.Get(id)
				if err != nil {
					t.Fatal(err)
				}
				nextPrice := int64(11000)
				subscription.NextPriceCents = &nextPrice
				subscription.NextPriceEffectiveDueDate = tc.effectiveDate
				if err := svc.Store.UpdateSubscription(subscription); err != nil {
					t.Fatal(err)
				}
			}
			if err := svc.SaveCustomerEmailTemplate("到期日期：{{.NextDueDate}}（{{.DueInText}}）\n本期应收：¥{{.AmountDue}}"); err != nil {
				t.Fatal(err)
			}
			if err := svc.SavePriceIncreaseCustomerEmailTemplate("生效日期：{{.NextDueDate}}（{{.DueInText}}）\n调整后每期价格：¥{{.AmountDue}}"); err != nil {
				t.Fatal(err)
			}
			svc.Config = config.Config{
				SMTPHost: "smtp.example.test", SMTPPort: 587, SMTPUsername: "sender@example.test",
				SMTPPassword: "test-password", SMTPFrom: "sender@example.test",
			}
			recorder := &recordingSender{}
			svc.Notify = notify.Registry{SMTP: recorder}

			views, err := svc.ListView()
			if err != nil {
				t.Fatal(err)
			}
			if len(views) != 1 || views[0].NextDueDate != "2026-12-30" || views[0].DaysRemaining != -1 {
				t.Fatalf("subscription card = %+v, want unpaid 2026-12-30 (1 day overdue)", views)
			}
			recipient, subject, body, err := svc.PreviewCustomerEmail(id)
			if err != nil {
				t.Fatal(err)
			}
			if body != tc.wantBody || !strings.Contains(subject, tc.wantSubject) {
				t.Errorf("preview = %q / %q, want %q / %q", subject, body, tc.wantSubject, tc.wantBody)
			}
			if err := svc.SendCustomerEmail(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			if recorder.calls != 1 || len(recorder.lastRecipients) != 1 || recorder.lastRecipients[0] != recipient ||
				recorder.lastTitle != subject || recorder.lastBody != body {
				t.Fatalf("SMTP message differs from preview: %+v", recorder)
			}
		})
	}
}
