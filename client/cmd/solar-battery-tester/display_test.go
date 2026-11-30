package main

import (
	"errors"
	"fmt"
	"image"
	"testing"
	"time"

	"periph.io/x/devices/v3/ssd1306/image1bit"
)

func TestScreenTimer(t *testing.T) {
	start := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	s := screen{
		lines:      [displayLines]string{"Battery 126", "Step 3 of 8", "Full charge"},
		timerLabel: "Time ",
		timerFrom:  start,
	}
	got := s.text(start.Add(1*time.Hour + 23*time.Minute + 45*time.Second + 600*time.Millisecond))
	want := [displayLines]string{"Battery 126", "Step 3 of 8", "Full charge", "Time 1h23m45s"}
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	// Without a timer the last line is left as it was given.
	s = screen{lines: [displayLines]string{"Waiting for battery", "", "", "Version 0.3.0"}}
	if got := s.text(start); got != s.lines {
		t.Errorf("got %q, want %q", got, s.lines)
	}
}

// Every screen the tester shows has to fit across the 128px display.
func TestScreensFitTheDisplay(t *testing.T) {
	img := image1bit.NewVerticalLSB(image.Rect(0, 0, oledWidth, oledHeight))
	stepNames := []string{"Balancing cells", "Initial discharge", "Full charge", "Over-current test",
		"Short circuit test", "Discharge at 2A", "Storage charge", "Monitoring"}

	screens := [][displayLines]string{
		{"Battery tester", "Version 10.10.10", "Starting"},
		{"Checking update", "Version 10.10.10"},
		{"Installing update", "Version 10.10.10", "Do not unplug"},
		{"Plug in a battery", "", "", "Version 10.10.10"},
		{"Battery 65535", "Uploading results"},
		{"Battery 65535", "PASSED", "Checked by server", "Plug in a battery"},
		{"Battery 65535", "PASSED", "Not uploaded", "Plug in a battery"},
		{"Battery 65535", "FAILED step 8 of 8", "Short circuit test", "Hold button 3s"},
		{"Battery 65535", "FAILED", "Server checks", "Hold button 3s"},
	}
	for _, name := range stepNames {
		screens = append(screens, [displayLines]string{"Battery 65535", "Step 8 of 8", name, "Time 23h59m59s"})
	}

	for _, lines := range screens {
		widths := drawLines(img, lines)
		for i, w := range widths {
			if w > oledWidth {
				t.Errorf("%q is %dpx wide, more than the %dpx display", lines[i], w, oledWidth)
			}
		}
	}
}

func TestFailedScreen(t *testing.T) {
	stepErr := &stepError{step: 4, steps: 8, name: "Over-current test", err: errors.New("over-current protection test failed")}
	got := failedScreen(126, stepErr)
	want := []string{"Battery 126", "FAILED step 4 of 8", "Over-current test", "Hold button 3s"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("step failure: got %q, want %q", got, want)
	}

	verdict := &runVerdict{Overall: "FAIL"}
	got = failedScreen(126, verdict.verdictError())
	want = []string{"Battery 126", "FAILED", "Server checks", "Hold button 3s"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("server failure: got %q, want %q", got, want)
	}
}

// A display with no screen behind it is still safe to use.
func TestNilDisplay(t *testing.T) {
	var d *display
	d.show("anything")
	d.showStep(1, 1, 8, "Balancing cells")
}

func TestStorageWindowErrorIsFound(t *testing.T) {
	err := fmt.Errorf("step: %w", storageWindowError{errors.New("pack did not settle")})
	if !errors.As(err, new(storageWindowError)) {
		t.Error("a wrapped storageWindowError should still be recognised")
	}
	if errors.As(errors.New("charge sequence timed out"), new(storageWindowError)) {
		t.Error("other errors aren't storageWindowErrors")
	}
}

func TestWaitForNextBattery(t *testing.T) {
	ch := make(chan BatteryStatus, 3)
	ch <- BatteryStatus{BatteryID: 126}
	ch <- BatteryStatus{BatteryID: 126}
	ch <- BatteryStatus{BatteryID: 127}
	next := waitForNextBattery(ch, 126)
	if next == nil || next.BatteryID != 127 {
		t.Errorf("got %+v, want battery 127", next)
	}
}
