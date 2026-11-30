// solar-battery-tester - Tests a solar battery pack using the solar-battery-tester HAT.
// Copyright (C) 2025, The Cacophony Project
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program. If not, see <http://www.gnu.org/licenses/>.

package main

import (
	"fmt"
	"time"
)

// How the balancing step decides a pack can't be balanced in a reasonable time.
//
// The pack balances itself: the battery's firmware (solar-battery-firmware,
// BQ76920::updateBalanceRoutine) bleeds the highest cell through the BQ76920's
// internal balance FET, one cell at a time, from a 60mV spread down to 30mV. That
// path is the 100Ω filter resistor either side of the cell (R1801-R1806 on the
// solar-BQ25798 board) and the FET (1-10Ω, 5Ω typical, at a 70% duty cycle), so a
// cell is bled at about 3.6V / 205Ω * 0.7 = 12mA.
//
// Each "cell" is five 18650s in parallel, about 11.5Ah. In the flat middle of the
// discharge curve that's around 0.05V/Ah, so 12mA brings the high cell down by
// about 0.6mV an hour. With two cells high, the firmware takes turns between
// them, so the highest cell, and with it the spread, falls at about half that:
// 0.3mV/h. That is the slowest a pack that is balancing properly should go, and
// the threshold is half of it again, so it's catching a pack whose balancing has
// stalled or gone backwards rather than one that is slow by design.
//
// For scale: two cells at 4V and one at 3V is about 20Ah to bleed at 12mA, which
// is a couple of months. balanceMaxDuration is the backstop for that.
const (
	// Readings this soon after the pack is plugged in aren't used for the rate:
	// the cells are still recovering from whatever was last done to them.
	balanceSettleDuration = time.Hour
	// The rate is the trend of the spread over this long. It has to be hours:
	// the battery reports whole millivolts, and at 0.3mV/h a single hour's
	// change is less than one count, so a short window measures the rounding
	// rather than the balancing. Six hours is a couple of counts at the
	// slowest healthy rate, which the trend over ~2000 readings resolves.
	balanceRateWindow = 6 * time.Hour
	// The spread has to be falling at least this fast, in mV per hour.
	minBalanceRateMVPerHour = 0.15
	// The longest the step waits, however well balancing is going.
	balanceMaxDuration = 7 * 24 * time.Hour

	// A cell this low is over-discharged, and the pack isn't charged or tested.
	minCellMV = 3000
	// It has to read that low this many times running (10s apart), so one bad
	// reading doesn't fail the test.
	lowCellReadings = 3
)

type spreadSample struct {
	at       time.Time
	spreadMV float64
}

// balanceMonitor watches the cells while the pack balances, for a cell that's too
// low or a spread that isn't coming down fast enough.
type balanceMonitor struct {
	start    time.Time
	samples  []spreadSample // the last balanceRateWindow of readings
	lowCount int
}

func newBalanceMonitor(start time.Time) *balanceMonitor {
	return &balanceMonitor{start: start}
}

// add takes the battery's reading at now, and returns an error when the pack has
// to fail.
func (m *balanceMonitor) add(now time.Time, s BatteryStatus) error {
	cells := []uint16{s.Cell1mV, s.Cell2mV, s.Cell3mV}
	lowest, lowestCell, highest := cells[0], 1, cells[0]
	for i, mV := range cells {
		if mV < lowest {
			lowest, lowestCell = mV, i+1
		}
		highest = max(highest, mV)
	}

	if lowest < minCellMV {
		m.lowCount++
		if m.lowCount >= lowCellReadings {
			return fmt.Errorf("cell %d is at %dmV, below %dmV", lowestCell, lowest, minCellMV)
		}
	} else {
		m.lowCount = 0
	}

	m.samples = append(m.samples, spreadSample{now, float64(highest - lowest)})
	cut := 0
	for cut < len(m.samples) && now.Sub(m.samples[cut].at) > balanceRateWindow {
		cut++
	}
	m.samples = m.samples[cut:]

	if now.Sub(m.start) < balanceSettleDuration+balanceRateWindow {
		// Only readings after the settling time count towards the rate, so the
		// first check waits for a whole window of them.
		return nil
	}
	rate := -spreadSlopePerHour(m.samples)
	if rate < minBalanceRateMVPerHour {
		return fmt.Errorf("cells are balancing too slowly: the %dmV spread is falling %.2fmV/h over the last %s, "+
			"under the %.2fmV/h needed", highest-lowest, rate, balanceRateWindow, minBalanceRateMVPerHour)
	}
	return nil
}

// cellLow says the last reading had a cell below minCellMV.
func (m *balanceMonitor) cellLow() bool {
	return m.lowCount > 0
}

// spreadSlopePerHour is the least-squares slope of the samples' spread, in mV per
// hour. Negative is the spread getting smaller.
func spreadSlopePerHour(samples []spreadSample) float64 {
	if len(samples) < 2 {
		return 0
	}
	t0 := samples[0].at
	var n, sumX, sumY, sumXY, sumXX float64
	for _, s := range samples {
		x := s.at.Sub(t0).Hours()
		n++
		sumX += x
		sumY += s.spreadMV
		sumXY += x * s.spreadMV
		sumXX += x * x
	}
	denom := n*sumXX - sumX*sumX
	if denom == 0 {
		return 0
	}
	return (n*sumXY - sumX*sumY) / denom
}
