package store

import (
	"fmt"
	"testing"
	"time"
)

func TestAuditWritesAndFilters(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if err := s.Audit(ctx, AuditEntry{Actor: "alpha", Event: "first", Bot: "alpha", Server: "mail", Detail: "d1"}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	at := clk.Now()
	if err := s.Audit(ctx, AuditEntry{Actor: "beta", Event: "second", Bot: "beta"}); err != nil {
		t.Fatal(err)
	}

	all, err := s.ListAudit(ctx, 10, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("ListAudit() = %d entries, %v; want 2", len(all), err)
	}
	if all[0].Event != "second" || !all[0].At.Equal(at) {
		t.Errorf("newest entry = %+v, want %q at %v (a zero At is the store's clock)", all[0], "second", at)
	}
	if all[1].Server != "mail" || all[1].Detail != "d1" {
		t.Errorf("older entry = %+v, want its fields kept", all[1])
	}
	if one, _ := s.ListAudit(ctx, 1, ""); len(one) != 1 || one[0].Event != "second" {
		t.Errorf("ListAudit(limit 1) = %+v, want only the newest", one)
	}
	if alpha, _ := s.ListAudit(ctx, 10, "alpha"); len(alpha) != 1 || alpha[0].Event != "first" {
		t.Errorf("ListAudit(bot alpha) = %+v, want only alpha's entry", alpha)
	}
}

func TestAuditPage(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	for i := 1; i <= 5; i++ {
		if err := s.Audit(ctx, AuditEntry{Actor: "t", Event: fmt.Sprintf("e%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		limit, offset int
		wantFirst     string
		wantLen       int
		wantMore      bool
	}{
		{limit: 2, offset: 0, wantFirst: "e5", wantLen: 2, wantMore: true},
		{limit: 2, offset: 2, wantFirst: "e3", wantLen: 2, wantMore: true},
		{limit: 2, offset: 4, wantFirst: "e1", wantLen: 1, wantMore: false},
		{limit: 5, offset: 0, wantFirst: "e5", wantLen: 5, wantMore: false},
		{limit: 2, offset: 9, wantLen: 0, wantMore: false},
	} {
		got, more, err := s.AuditPage(ctx, tc.limit, tc.offset)
		if err != nil || len(got) != tc.wantLen || more != tc.wantMore {
			t.Errorf("AuditPage(%d, %d) = %d entries, more %v, %v; want %d entries, more %v",
				tc.limit, tc.offset, len(got), more, err, tc.wantLen, tc.wantMore)
			continue
		}
		if tc.wantLen > 0 && got[0].Event != tc.wantFirst {
			t.Errorf("AuditPage(%d, %d) first = %q, want %q", tc.limit, tc.offset, got[0].Event, tc.wantFirst)
		}
	}
}
