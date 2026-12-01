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
	"image"
	"sync"
	"time"

	"github.com/pbnjay/pixfont"
	"periph.io/x/conn/v3/i2c"
	"periph.io/x/devices/v3/ssd1306"
	"periph.io/x/devices/v3/ssd1306/image1bit"
)

// The OLED on the HAT (OLED1, an HS91L02W2C01) is a 0.91" 128x32 SSD1306 on the
// I2C bus at 0x3C, which ssd1306.NewI2C assumes.
const (
	oledWidth  = 128
	oledHeight = 32
	// Four lines of the 8px font fill the 32px screen.
	displayLines = 4
	// How often the screen is redrawn, so the step timer ticks over.
	displayRefresh = time.Second
)

// screen is what the OLED shows: up to four lines of text. When timerFrom is
// set, the last line is timerLabel followed by how long it has been since then,
// and is filled in afresh on every redraw.
type screen struct {
	lines      [displayLines]string
	timerLabel string
	timerFrom  time.Time
}

// text is the screen's lines as they should be drawn at now.
func (s screen) text(now time.Time) [displayLines]string {
	lines := s.lines
	if !s.timerFrom.IsZero() {
		lines[displayLines-1] = s.timerLabel + fmtElapsed(now.Sub(s.timerFrom))
	}
	return lines
}

// fmtElapsed is a duration to the second, like "1h23m45s".
func fmtElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Truncate(time.Second).String()
}

// display shows the tester's status on the OLED. A tester without a working
// screen still tests batteries: every method is safe to call when no screen was
// found, it just shows nothing.
type display struct {
	mu      sync.Mutex
	current screen
	changed chan struct{}
	dev     *ssd1306.Dev
}

// newDisplay starts the OLED on bus. Not finding one is logged rather than
// returned, since the screen is only there to help whoever is at the bench.
func newDisplay(bus i2c.Bus) *display {
	d := &display{changed: make(chan struct{}, 1)}
	dev, err := ssd1306.NewI2C(bus, &ssd1306.Opts{
		W: oledWidth,
		H: oledHeight,
		// 128x32 panels wire the COM pins sequentially; with the
		// alternative layout every other row is missing.
		Sequential: true,
	})
	if err != nil {
		log.Warnf("No OLED display found, carrying on without it: %v", err)
		return d
	}
	d.dev = dev
	go d.run()
	return d
}

// show replaces what is on the screen with lines.
func (d *display) show(lines ...string) {
	var s screen
	copy(s.lines[:], lines)
	d.set(s)
}

// showWithTimer is show with the last line counting up from since.
func (d *display) showWithTimer(timerLabel string, since time.Time, lines ...string) {
	var s screen
	copy(s.lines[:displayLines-1], lines)
	s.timerLabel = timerLabel
	s.timerFrom = since
	d.set(s)
}

// showStep is the screen while a test is running: the battery, which step of
// how many, the step's name and how long it has been running.
func (d *display) showStep(batteryID, step, steps int, name string) {
	d.showWithTimer("Time ", time.Now(),
		fmt.Sprintf("Battery %d", batteryID),
		fmt.Sprintf("Step %d of %d", step, steps),
		name,
	)
}

func (d *display) set(s screen) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.current = s
	d.mu.Unlock()
	select {
	case d.changed <- struct{}{}:
	default:
	}
}

// run redraws the screen whenever it changes, and every displayRefresh so a
// timer keeps counting. Only a screen that looks different is sent, as the
// display shares the I2C bus with the sensors.
func (d *display) run() {
	img := image1bit.NewVerticalLSB(image.Rect(0, 0, oledWidth, oledHeight))
	ticker := time.NewTicker(displayRefresh)
	defer ticker.Stop()

	var drawn [displayLines]string
	first := true
	for {
		d.mu.Lock()
		lines := d.current.text(time.Now())
		d.mu.Unlock()

		if first || lines != drawn {
			drawLines(img, lines)
			if err := d.dev.Draw(img.Bounds(), img, image.Point{}); err != nil {
				log.Warnf("Drawing on the OLED: %v", err)
			} else {
				drawn = lines
				first = false
			}
		}

		select {
		case <-d.changed:
		case <-ticker.C:
		}
	}
}

// oledFont is the 8px font, proportionally spaced so about 20 characters fit
// across the screen.
func oledFont() *pixfont.PixFont {
	font := pixfont.Font8x8
	font.SetVariableWidth(true)
	return font
}

// drawLines clears img and writes lines on it, one per 8px row. It returns how
// wide each line came out, in pixels: anything past oledWidth is cut off.
func drawLines(img *image1bit.VerticalLSB, lines [displayLines]string) [displayLines]int {
	font := oledFont()
	clear(img.Pix)
	var widths [displayLines]int
	for i, line := range lines {
		widths[i] = font.DrawString(img, 0, i*font.GetHeight(), line, image1bit.On)
	}
	return widths
}
