package main

import (
	"math"
	"strings"
	"testing"
	"time"
)

const readingInterval = 10 * time.Second

func cellsStatus(c1, c2, c3 uint16) BatteryStatus {
	return BatteryStatus{Cell1mV: c1, Cell2mV: c2, Cell3mV: c3}
}

// runMonitor feeds a reading every 10s for d, with the spread from spreadAt,
// and returns when the first error came, and the error.
func runMonitor(d time.Duration, spreadAt func(t time.Duration) float64) (time.Duration, error) {
	start := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	m := newBalanceMonitor(start)
	for t := time.Duration(0); t <= d; t += readingInterval {
		spread := spreadAt(t)
		s := cellsStatus(3600, 3600, uint16(3600+math.Round(spread)))
		if err := m.add(start.Add(t), s); err != nil {
			return t, err
		}
	}
	return 0, nil
}

func TestBalanceMonitorRate(t *testing.T) {
	t.Run("balancing at the expected rate", func(t *testing.T) {
		// 0.3mV/h, the slowest a healthy pack should go, with a count of noise.
		at, err := runMonitor(12*time.Hour, func(t time.Duration) float64 {
			noise := float64(int(t/readingInterval)%3 - 1)
			return 900 - 0.3*t.Hours() + noise
		})
		if err != nil {
			t.Errorf("failed at %s: %v", at, err)
		}
	})

	t.Run("stalled", func(t *testing.T) {
		at, err := runMonitor(12*time.Hour, func(time.Duration) float64 { return 900 })
		if err == nil || !strings.Contains(err.Error(), "too slowly") {
			t.Fatalf("got %v, want a too slowly error", err)
		}
		// Not before the settling hour plus a whole window of readings.
		if at < balanceSettleDuration+balanceRateWindow {
			t.Errorf("failed at %s, before the first check", at)
		}
	})

	t.Run("getting worse", func(t *testing.T) {
		_, err := runMonitor(12*time.Hour, func(t time.Duration) float64 { return 100 + 5*t.Hours() })
		if err == nil {
			t.Error("want an error for a spread that's growing")
		}
	})

	t.Run("first hour is ignored", func(t *testing.T) {
		// Wildly settling for the first hour, then coming down steadily.
		at, err := runMonitor(6*time.Hour, func(t time.Duration) float64 {
			if t < time.Hour {
				return 600 + 300*math.Sin(t.Minutes())
			}
			return 900 - t.Hours()
		})
		if err != nil {
			t.Errorf("failed at %s: %v", at, err)
		}
	})
}

func TestBalanceMonitorLowCell(t *testing.T) {
	start := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)

	m := newBalanceMonitor(start)
	var err error
	for i := range lowCellReadings {
		err = m.add(start.Add(time.Duration(i)*readingInterval), cellsStatus(4000, 2950, 4000))
		if i < lowCellReadings-1 && (err != nil || !m.cellLow()) {
			t.Fatalf("reading %d: got %v, low %v; want it waiting for more readings", i+1, err, m.cellLow())
		}
	}
	if err == nil || !strings.Contains(err.Error(), "cell 2 is at 2950mV") {
		t.Errorf("got %v, want cell 2 to fail", err)
	}

	// One low reading among good ones doesn't count.
	m = newBalanceMonitor(start)
	for i, c := range []uint16{2950, 3600, 2950, 3600, 2950} {
		if err := m.add(start.Add(time.Duration(i)*readingInterval), cellsStatus(3600, c, 3600)); err != nil {
			t.Fatalf("reading %d: %v", i+1, err)
		}
	}
	if !m.cellLow() {
		t.Error("the last reading was low, so cellLow should say so")
	}
}

func TestSpreadSlopePerHour(t *testing.T) {
	start := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	var samples []spreadSample
	for i := range 361 {
		at := start.Add(time.Duration(i) * readingInterval)
		samples = append(samples, spreadSample{at, 500 - 2*at.Sub(start).Hours()})
	}
	if got := spreadSlopePerHour(samples); math.Abs(got+2) > 1e-9 {
		t.Errorf("slope = %v, want -2", got)
	}
	if got := spreadSlopePerHour(samples[:1]); got != 0 {
		t.Errorf("slope of one sample = %v, want 0", got)
	}
}

func TestBalancingCells(t *testing.T) {
	for _, tc := range []struct {
		cellbal byte
		want    string
	}{
		{0x00, ""},
		{0x01, "1"},
		{0x02, "2"},
		{0x10, "3"},
		{0x11, "1+3"},
		// CB3 and CB4 aren't wired to a cell in a 3S pack.
		{0x0C, ""},
	} {
		s := BatteryStatus{}
		s.BQStat[1] = tc.cellbal
		if got := balancingCells(s); got != tc.want {
			t.Errorf("CELLBAL1 %#02x: got %q, want %q", tc.cellbal, got, tc.want)
		}
	}
}

func TestQuickBudget(t *testing.T) {
	unlimited := newQuickBudget(0)
	if unlimited.spent() || unlimited.minutesLeft() != 0 {
		t.Errorf("no duration: spent %v, minutesLeft %d; want false, 0", unlimited.spent(), unlimited.minutesLeft())
	}

	b := newQuickBudget(2)
	if b.spent() || b.minutesLeft() != 2 {
		t.Errorf("fresh 2 min budget: spent %v, minutesLeft %d; want false, 2", b.spent(), b.minutesLeft())
	}

	// Nearly or wholly spent still gives at least a minute, never the 0 that
	// means "no limit".
	b.deadline = time.Now().Add(10 * time.Second)
	if b.minutesLeft() != 1 {
		t.Errorf("10s left: minutesLeft %d, want 1", b.minutesLeft())
	}
	b.deadline = time.Now().Add(-time.Second)
	if !b.spent() || b.minutesLeft() != 1 {
		t.Errorf("spent: spent %v, minutesLeft %d; want true, 1", b.spent(), b.minutesLeft())
	}
}
