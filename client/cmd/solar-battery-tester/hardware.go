package main

import (
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"periph.io/x/conn/v3/gpio"
	"periph.io/x/conn/v3/gpio/gpioreg"
	"periph.io/x/conn/v3/i2c"
	"periph.io/x/conn/v3/i2c/i2creg"
)

// GPIO pin assignments from schematic (solar-battery-tester.kicad_sch).
const (
	pinChargeEn            = "GPIO17"
	pinEnShort             = "GPIO12"
	pinEnFan               = "GPIO4"
	pinBatterySenseDigital = "GPIO7"
	pinAdcReady            = "GPIO27"
	pinLedR                = "GPIO6"
	pinLedG                = "GPIO5"
	pinLedB                = "GPIO7"
	// SW2, through R39 to ground with no pull-up on the board: active low,
	// using the Pi's own pull-up.
	pinButton = "GPIO8"

	pinCCLoad1 = "GPIO21"
	pinCCLoad2 = "GPIO26"
	pinCCLoad3 = "GPIO20"
	pinCCLoad4 = "GPIO19"
	pinCCLoad5 = "GPIO16"
	pinCCLoad6 = "GPIO13"
)

// Shunt resistance on the solar-battery-tester PCB (R412 for charge, R420 for discharge).
const pcbShuntOhms = 0.060

// I2C device addresses.
const (
	i2cAddrADS1115         = 0x48 // ADDR pin tied to GND
	i2cAddrINA219Charge    = 0x40 // U404: A0=GND, A1=GND
	i2cAddrINA219Discharge = 0x41 // U405: A0=VDD, A1=GND
)

// Battery voltage divider: Sense series resistor (2.2k) R417=330kΩ (top), R418=100kΩ (bottom).
const battVoltDividerRatio = (2.2 + 330.0 + 100.0) / 100.0

type hardware struct {
	bus      i2c.BusCloser
	chargeEn gpio.PinOut
	enShort  gpio.PinOut
	enFan    gpio.PinOut
	ledR     gpio.PinOut
	ledG     gpio.PinOut
	ledB     gpio.PinOut
	ccLoads  [6]gpio.PinOut
	button   gpio.PinIn
	ledChan  chan [3]led
	display  *display

	chargeMonitor    *INA219
	dischargeMonitor *INA219
	adc              *ADS1115
}

func newHardware() (*hardware, error) {
	bus, err := i2creg.Open("")
	if err != nil {
		return nil, fmt.Errorf("open I2C bus: %v", err)
	}

	hw := &hardware{bus: bus}

	outputPinDefs := []struct {
		name string
		pin  *gpio.PinOut
	}{
		{pinChargeEn, &hw.chargeEn},
		{pinEnShort, &hw.enShort},
		{pinEnFan, &hw.enFan},
		{pinLedR, &hw.ledR},
		{pinLedG, &hw.ledG},
		{pinLedB, &hw.ledB},
		{pinCCLoad1, &hw.ccLoads[0]},
		{pinCCLoad2, &hw.ccLoads[1]},
		{pinCCLoad3, &hw.ccLoads[2]},
		{pinCCLoad4, &hw.ccLoads[3]},
		{pinCCLoad5, &hw.ccLoads[4]},
		{pinCCLoad6, &hw.ccLoads[5]},
	}
	for _, pd := range outputPinDefs {
		p := gpioreg.ByName(pd.name)
		if p == nil {
			return nil, fmt.Errorf("GPIO pin %s not found", pd.name)
		}
		if err := p.Out(gpio.Low); err != nil {
			return nil, fmt.Errorf("set %s as output: %v", pd.name, err)
		}
		*pd.pin = p
	}

	button := gpioreg.ByName(pinButton)
	if button == nil {
		return nil, fmt.Errorf("GPIO pin %s not found", pinButton)
	}
	if err := button.In(gpio.PullUp, gpio.NoEdge); err != nil {
		return nil, fmt.Errorf("set %s as input: %v", pinButton, err)
	}
	hw.button = button

	hw.chargeMonitor = &INA219{dev: &i2c.Dev{Bus: bus, Addr: i2cAddrINA219Charge}, ShuntOhms: pcbShuntOhms}
	if err := hw.chargeMonitor.init(); err != nil {
		return nil, fmt.Errorf("init charge INA219: %v", err)
	}

	hw.dischargeMonitor = &INA219{dev: &i2c.Dev{Bus: bus, Addr: i2cAddrINA219Discharge}, ShuntOhms: pcbShuntOhms}
	if err := hw.dischargeMonitor.init(); err != nil {
		return nil, fmt.Errorf("init discharge INA219: %v", err)
	}

	hw.adc = &ADS1115{dev: &i2c.Dev{Bus: bus, Addr: i2cAddrADS1115}}

	hw.display = newDisplay(bus)

	hw.ledChan = make(chan [3]led)
	go ledHandler(hw, hw.ledChan)

	return hw, nil
}

func (hw *hardware) close() {
	hw.setChargeEnable(false)
	hw.setShortCircuit(false)
	hw.setCCLoads(0)
	hw.setLEDs(led{}, led{}, led{})
	hw.bus.Close()
	time.Sleep(100 * time.Millisecond)
}

func (hw *hardware) setChargeEnable(enable bool) error {
	if enable {
		log.Println("Enabling battery charge...")
	} else {
		log.Println("Disabling battery charge...")
	}
	return hw.chargeEn.Out(gpioLevel(enable))
}

func (hw *hardware) setShortCircuit(enable bool) error {
	return hw.enShort.Out(gpioLevel(enable))
}

func (hw *hardware) setFan(enable bool) error {
	return hw.enFan.Out(gpioLevel(enable))
}

// buttonPressed reports whether the button is being held down right now.
func (hw *hardware) buttonPressed() bool {
	return hw.button.Read() == gpio.Low
}

type led struct {
	on     bool          // If the LED should be on or off
	period time.Duration // Set period to 0 for solid, non 0 for flashing
}

// setLEDs sends the desired r, g, b state to ledHandler for it to apply.
func (hw *hardware) setLEDs(r, g, b led) {
	hw.ledChan <- [3]led{r, g, b}
}

func (hw *hardware) solidLED(r, g, b bool) {
	hw.ledChan <- [3]led{{on: r}, {on: g}, {on: b}}
}

// Give the period in milliseconds.
func (hw *hardware) flashLED(r, g, b int) {
	hw.ledChan <- [3]led{
		{on: r > 0, period: time.Duration(r) * time.Millisecond},
		{on: g > 0, period: time.Duration(g) * time.Millisecond},
		{on: b > 0, period: time.Duration(b) * time.Millisecond},
	}
}

// ledHandler owns the physical LED state. It applies whatever [3]led state is
// sent on channel, and if one of the colors is flashing, toggles it on the
// requested period. Only one color is expected to be flashing at a time.
func ledHandler(hw *hardware, channel chan [3]led) {
	var current [3]led
	var ticker *time.Ticker
	var tick <-chan time.Time
	on := true

	// LED GPIOs are active-low: driving the pin LOW turns the LED on.
	apply := func() {
		r, g, b := current[0].on && on, current[1].on && on, current[2].on && on
		// log.Infof("Setting LED: %v %v %v", r, g, b)
		if err := hw.ledR.Out(gpioLevel(!r)); err != nil {
			log.Warnf("Setting LED: %v", err)
		}
		if err := hw.ledG.Out(gpioLevel(!g)); err != nil {
			log.Warnf("Setting LED: %v", err)
		}
		if err := hw.ledB.Out(gpioLevel(!b)); err != nil {
			log.Warnf("Setting LED: %v", err)
		}
	}

	// A nil tick channel blocks forever, so the flash case is simply
	// inert until a flashing color starts a ticker.
	for {
		select {
		case rgb := <-channel:
			if ticker != nil {
				ticker.Stop()
				ticker = nil
				tick = nil
			}
			current = rgb
			on = true
			apply()

			period := time.Duration(0)
			for _, l := range current {
				if l.period != 0 {
					period = l.period
					break
				}
			}
			if period != 0 {
				ticker = time.NewTicker(period)
				tick = ticker.C
			}

		case <-tick:
			on = !on
			apply()
		}
	}
}

// setCCLoads enables `count` randomly-selected CC loads (0–6) and controls the fan.
// Each load draws ~500mA; the fan runs whenever any loads are active.
func (hw *hardware) setCCLoads(count int) error {
	if count < 0 || count > 6 {
		return fmt.Errorf("invalid CC load count %d (must be 0-6)", count)
	}

	indices := []int{0, 1, 2, 3, 4, 5}
	rand.Shuffle(len(indices), func(i, j int) { indices[i], indices[j] = indices[j], indices[i] })
	enabled := make(map[int]bool, count)
	for _, idx := range indices[:count] {
		enabled[idx] = true
	}
	for i := range 6 {
		if err := hw.ccLoads[i].Out(gpioLevel(enabled[i])); err != nil {
			return fmt.Errorf("set CC load %d: %v", i+1, err)
		}
	}
	current := 0.5 * float64(count)
	log.Infof("Set %d CC loads (current = %.1fA)", count, current)
	return hw.setFan(count > 0)
}

// withRetry calls fn up to n times, logging a warning on each transient failure.
func withRetry(name string, n int, fn func() error) error {
	var lastErr error
	for i := 0; i < n; i++ {
		if lastErr = fn(); lastErr == nil {
			return nil
		}
		if i < n-1 {
			log.Warnf("Failed reading %s (attempt %d/%d): %v", name, i+1, n, lastErr)
		}
	}
	return lastErr
}

// readChargeMonitor returns bus voltage (V) and shunt current (A) for the charge path.
func (hw *hardware) readChargeMonitor() (voltage, current float64, err error) {
	err = withRetry("charge monitor", 3, func() error {
		voltage, current, err = hw.chargeMonitor.read()
		return err
	})
	return
}

// readDischargeMonitor returns bus voltage (V) and shunt current (A) for the discharge path.
func (hw *hardware) readDischargeMonitor() (voltage, current float64, err error) {
	err = withRetry("discharge monitor", 3, func() error {
		voltage, current, err = hw.dischargeMonitor.read()
		return err
	})
	return
}

// readBatteryVoltage returns the battery pack voltage in volts via the ADS1115.
func (hw *hardware) readBatteryVoltage() (volts float64, err error) {
	err = withRetry("battery voltage", 3, func() error {
		raw, err := hw.adc.readChannel(0)
		if err != nil {
			return err
		}
		volts = raw * battVoltDividerRatio
		return nil
	})
	return
}

// NCP18XH103F03RB NTC thermistor: 10kΩ @ 25°C, B = 3380K.
// Table entries are (temperature °C, resistance kΩ), sorted ascending by temperature.
type ntcPoint struct{ tempC, resKOhm float64 }

var ntcTable = []ntcPoint{
	{-40, 195.652}, {-35, 148.171}, {-30, 113.347}, {-25, 87.559}, {-20, 68.237}, {-15, 53.650},
	{-10, 42.506}, {-5, 33.892}, {0, 27.219}, {5, 22.021}, {10, 17.926}, {15, 14.674},
	{20, 12.081}, {25, 10.000}, {30, 8.315}, {35, 6.948}, {40, 5.834}, {45, 4.917},
	{50, 4.161}, {55, 3.535}, {60, 3.014}, {65, 2.586}, {70, 2.228}, {75, 1.925},
	{80, 1.669}, {85, 1.452}, {90, 1.268}, {95, 1.110}, {100, 0.974}, {105, 0.858},
	{110, 0.758}, {115, 0.672}, {120, 0.596}, {125, 0.531},
}

const (
	ntcPullUpOhms = 10000.0 // R419 = 10kΩ pull-up to +3V3_Lin
	ntcVcc        = 3.3     // +3V3_Lin supply voltage
)

// voltageToTemperature converts an ADS1115 voltage (V) from the thermistor divider to °C.
// The thermistor is on the high side so we need to convert the voltage reading is of the 10k resistor
// and should be converted to the voltage of the thermistor.
func voltageToTemperature(v float64) (float64, error) {
	if v <= 0 || v >= ntcVcc {
		return 0, fmt.Errorf("temperature voltage %.3fV out of range (0–%.1fV)", v, ntcVcc)
	}
	// Convert voltage of 10k to voltage of thermistor
	v = 3.3 - v
	resKOhm := (ntcPullUpOhms / 1000.0) * v / (ntcVcc - v)
	// Table is sorted ascending by temp, descending by resistance.
	for i := 0; i < len(ntcTable)-1; i++ {
		hi := ntcTable[i]
		lo := ntcTable[i+1]
		if resKOhm <= hi.resKOhm && resKOhm >= lo.resKOhm {
			t := lo.tempC + (hi.tempC-lo.tempC)*(resKOhm-lo.resKOhm)/(hi.resKOhm-lo.resKOhm)
			return t, nil
		}
	}
	return 0, fmt.Errorf("thermistor resistance %.3fkΩ out of table range", resKOhm)
}

// readCCTemperature returns the temperature in °C from the NTC thermistor on J405.
func (hw *hardware) readCCTemperature() (tempC float64, err error) {
	err = withRetry("temperature", 3, func() error {
		v, e := hw.adc.readChannel(1)
		if e != nil {
			return e
		}
		tempC, e = voltageToTemperature(v)
		return e
	})
	return
}

func (hw *hardware) readHatTemperature() (tempC float64, err error) {
	err = withRetry("temperature", 3, func() error {
		v, e := hw.adc.readChannel(2)
		if e != nil {
			return e
		}
		tempC, e = voltageToTemperature(v)
		return e
	})
	return
}

func gpioLevel(high bool) gpio.Level {
	if high {
		return gpio.High
	}
	return gpio.Low
}

// func (hw *hardware) testCharge(battStateChan chan BatteryStatus) (bool, error) {
// 	// Enable battery charging
// 	if err := hw.setChargeEnable(true); err != nil {
// 		log.Printf("Error setting charge enable: %v", err)
// 	}
// 	defer func() {
// 		hw.setChargeEnable(false)
// 	}()

// 	log.Println("Waiting for battery status.")
// 	<-battStateChan

// 	// Get new status
// 	log.Println("Waiting for battery status.")
// 	batteryState := <-battStateChan
// 	log.Infof("Battery status: %+v", batteryState)

// 	const (
// 		notCharging chargingStatus = iota
// 		trickleCharge
// 		preCharge
// 		fastChargeCC
// 		taperChargeCV
// 		reserved
// 		topOffTimerActivatedCharging
// 		chargeTerminationDone
// 	)

// 	validChargeState := []chargingStatus{
// 		trickleCharge,
// 		preCharge,
// 		fastChargeCC,
// 		taperChargeCV,
// 		topOffTimerActivatedCharging,
// 		chargeTerminationDone,
// 	}

// 	// Check if valid charging state
// 	validChargingState := slices.Contains(validChargeState, batteryState.chargingStatus)
// 	if !validChargingState {
// 		log.Infof("Battery is not in a valid charging state: %s", batteryState.chargingStatus)
// 		return false, nil
// 	}

// 	// Check Power Good
// 	if !batteryState.powerGood {
// 		log.Info("Battery power is not good.")
// 		return false, nil
// 	}

// 	log.Info("Battery is in a valid charging state.")
// 	return true, nil
// }

// func (hw *hardware) testDischarge(battStateChan chan BatteryStatus) (bool, error) {
// 	log.Println("Waiting for battery status.")
// 	<-battStateChan

// 	hw.setCCLoads(2)
// 	defer hw.setCCLoads(0)

// 	// Get new status
// 	log.Println("Waiting for battery status.")
// 	batteryState := <-battStateChan
// 	log.Infof("Battery status: %+v", batteryState)

// 	voltage, current, err := hw.readDischargeMonitor()
// 	if err != nil {
// 		return false, fmt.Errorf("reading discharge monitor: %v", err)
// 	}
// 	log.Println(voltage, current)

// 	current = math.Abs(current)

// 	if current < 0.9 {
// 		log.Println("Current too low.")
// 		return false, nil
// 	}
// 	if current > 1.1 {
// 		log.Println("Current too high.")
// 		return false, nil
// 	}

// 	log.Println("Passed discharge test.")

// 	return true, nil
// }

// overCurrentDischargeTest will return true if the battery passes the test.
func (hw *hardware) overCurrentDischargeTest(battStateChan chan BatteryStatus) (bool, error) {
	// Disable battery charging
	if err := hw.setChargeEnable(false); err != nil {
		log.Printf("Error setting charge enable: %v", err)
	}

	log.Println("Waiting for battery status.")
	<-battStateChan

	// Status every 10 seconds so we wait 9 seconds after the last one to get a status quickly after triggering OCD
	time.Sleep(time.Second * 9)

	// Take battery voltage reading before triggering discharge.
	batterySenseVoltage, err := hw.readBatteryVoltage()
	if err != nil {
		return false, fmt.Errorf("reading battery voltage: %v", err)
	}
	voltage, current, err := hw.readDischargeMonitor()
	if err != nil {
		log.Errorf("Reading charge monitor: %v", err)
		return false, err
	}

	// Trigger over current discharge.
	log.Info("Triggering over current discharge.")
	hw.setCCLoads(6)
	defer hw.setCCLoads(0)
	time.Sleep(200 * time.Millisecond)

	// Take battery voltage reading during OCD
	ocdBatterySenseVoltage, err := hw.readBatteryVoltage()
	if err != nil {
		return false, fmt.Errorf("reading battery voltage: %v", err)
	}
	ocdVoltage, ocdCurrent, err := hw.readDischargeMonitor()
	if err != nil {
		log.Errorf("Reading charge monitor: %v", err)
		return false, err
	}
	log.Info("Stopping over current discharge.")
	hw.setCCLoads(0)

	log.Info("Waiting for battery voltage to recover.")
	recovered := false
	for range 20 {
		time.Sleep(time.Second)
		batV, err := hw.readBatteryVoltage()
		if err != nil {
			return false, fmt.Errorf("reading battery voltage: %v", err)
		}
		if batV > 9 {
			log.Println("Battery voltage recovered.")
			recovered = true
			break
		}
	}
	if !recovered {
		log.Println("Battery voltage did not recover.")
		return false, nil
	}

	log.Infof("Before OCD; Sense Voltage: %v, Battery Voltage: %v, Current: %v",
		fmtF(batterySenseVoltage), fmtF(voltage), fmtF(current))
	log.Infof("During OCD; Sense Voltage: %v, Battery Voltage: %v, Current: %v",
		fmtF(ocdBatterySenseVoltage), fmtF(ocdVoltage), fmtF(ocdCurrent))

	if math.Abs(ocdCurrent) > 0.050 {
		log.Error("Current during over current discharge too high.")
		return false, nil
	}

	return true, nil
}

func (hw *hardware) testShortCircuit(battStateChan chan BatteryStatus) (bool, error) {
	log.Println("Waiting for battery status.")
	<-battStateChan

	// Waiting just before next reading to make a short.
	time.Sleep(time.Second * 9)

	// Shorting battery
	log.Info("Triggering short circuit...")
	if err := hw.setShortCircuit(true); err != nil {
		return false, fmt.Errorf("setting short circuit: %v", err)
	}
	defer hw.setShortCircuit(false)

	// Give it 1ms to trigger the protection
	time.Sleep(1 * time.Millisecond)

	// Read the discharge monitor
	voltage, current, err := hw.readDischargeMonitor()
	if err != nil {
		return false, fmt.Errorf("reading discharge monitor: %v", err)
	}

	// Disable short
	if err := hw.setShortCircuit(false); err != nil {
		return false, fmt.Errorf("setting short circuit: %v", err)
	}

	// Check if short protection triggered
	log.Infof("Short circuit; Voltage: %v, Current: %v", fmtF(voltage), fmtF(current))
	if math.Abs(current) > 0.1 {
		log.Println("Current too high.")
		return false, nil
	}

	// Enable charge to enable battery pack again.
	if err := hw.setChargeEnable(true); err != nil {
		return false, fmt.Errorf("setting charge enable: %v", err)
	}
	time.Sleep(10 * time.Second)

	log.Info("Waiting for battery voltage to recover.")
	recovered := false
	for range 20 {
		time.Sleep(time.Second)
		batV, err := hw.readBatteryVoltage()
		log.Infof("Battery voltage: %v", fmtF(batV))
		if err != nil {
			return false, fmt.Errorf("reading battery voltage: %v", err)
		}
		if batV > 8.5 {
			log.Println("Battery voltage recovered.")
			recovered = true
			break
		}
	}
	if !recovered {
		log.Println("Battery voltage did not recover.")
		return false, nil
	}

	// TODO In firmware make flag in state so we can check if short circuit triggered in last minute.

	return true, nil
}

type hardwareState struct {
	dischargeCurrent float64
	chargeCurrent    float64
	dischargeVoltage float64
	chargeVoltage    float64
	senseVoltage     float64
	ccLoadTemp       float64
}

func (hw *hardware) readSensors() *hardwareState {
	dischargeVoltage, dischargeCurrent, err := hw.readDischargeMonitor()
	if err != nil {
		log.Warnf("Reading charge monitor: %v", err)
		return nil
	}
	chargeVoltage, chargeCurrent, err := hw.readChargeMonitor()
	if err != nil {
		log.Warnf("Reading charge monitor: %v", err)
		return nil
	}
	ccLoadTemp, err := hw.readCCTemperature()
	if err != nil {
		log.Warnf("Reading temperature: %v", err)
		return nil
	}
	senseVoltage, err := hw.readBatteryVoltage()
	if err != nil {
		log.Warnf("Reading battery voltage: %v", err)
		return nil
	}

	return &hardwareState{
		dischargeCurrent: dischargeCurrent,
		chargeCurrent:    chargeCurrent,
		dischargeVoltage: dischargeVoltage,
		chargeVoltage:    chargeVoltage,
		senseVoltage:     senseVoltage,
		ccLoadTemp:       ccLoadTemp,
	}
}

// runChargeSeq will charge the battery to the target voltage. If you want to charge until the battery is fill leave targetVoltage = 0.
func (hw *hardware) runChargeSeq(battStateChan chan BatteryStatus, targetVoltage float64, dataDir, prefix string, duration int) error {
	if targetVoltage == 0 {
		log.Info("Running charge sequence until battery is full")
	} else {
		log.Infof("Running charge sequence to %.1fV", targetVoltage)
	}

	if err := hw.setChargeEnable(true); err != nil {
		return fmt.Errorf("setting charge enable: %v", err)
	}
	defer func() {
		if err := hw.setChargeEnable(false); err != nil {
			log.Errorf("setting charge enable: %v", err)
		}
	}()

	if err := hw.setCCLoads(0); err != nil {
		return fmt.Errorf("setting CC loads: %v", err)
	}

	cleanupFunc, writer, err := makeStateCSVWriter(dataDir, prefix)
	if err != nil {
		return err
	}
	defer cleanupFunc()

	timeout := time.After(chargeTimeoutDuration)
	if duration > 0 {
		timeout = time.After(time.Duration(duration) * time.Minute)
	}
	var lastReportTime time.Time
	for {
		select {
		case <-timeout:
			if duration > 0 {
				log.Info("Exiting charge sequence early for quick test.")
				return nil
			}
			return fmt.Errorf("charge sequence timed out after %s", chargeTimeoutDuration)
		case batteryState := <-battStateChan:

			// Read the sensors on the HAT
			hardwareState := hw.readSensors()
			if err := writeCSVState(hardwareState, batteryState, writer); err != nil {
				return err
			}

			if time.Since(lastReportTime) > logRate {
				lastReportTime = time.Now()
				log.Printf("Charging: %dmV %dmA", batteryState.VbatmV, batteryState.IbatmA)
			}

			// Write date to CSV file
			if err := writeCSVState(hardwareState, batteryState, writer); err != nil {
				return err
			}

			// Check if the charge sequence is complete
			if batteryState.chargingStatus == chargeTerminationDone {
				log.Info("Battery full charged. Ending charge sequence.")
				return nil
			}

			// Check if target voltage has been reached
			if targetVoltage != 0 {
				if batteryState.VbatmV >= uint16(targetVoltage*1000) {
					log.Info("Target voltage reached. Ending charge sequence.")
					return nil
				}
			}
		}
	}
}

func (hw *hardware) runMonitorTest(battStateChan chan BatteryStatus, dataDir string, testDuration int) error {
	// Disable charging
	if err := hw.setChargeEnable(false); err != nil {
		return fmt.Errorf("setting charge enable: %v", err)
	}

	// Disable CC loads
	if err := hw.setCCLoads(0); err != nil {
		return fmt.Errorf("setting CC loads: %v", err)
	}

	cleanup, writer, err := makeStateCSVWriter(dataDir, "monitoring")
	if err != nil {
		return err
	}
	defer cleanup()

	monitorDuration := 12 * time.Hour
	if testDuration > 0 {
		monitorDuration = time.Duration(testDuration) * time.Minute
	}

	monitorUntil := time.After(monitorDuration)
	var lastReportTime time.Time

	log.Infof("Starting monitoring sequence for %s", monitorDuration.String())
	for {
		select {
		case <-monitorUntil:
			if testDuration > 0 {
				log.Info("Exiting monitoring sequence early for quick test.")
				return nil
			}
			log.Info("Monitoring sequence finished.")
			return nil
		case batteryState := <-battStateChan:
			// Read the sensors on the HAT
			hardwareState := hw.readSensors()
			if err := writeCSVState(hardwareState, batteryState, writer); err != nil {
				return err
			}

			if time.Since(lastReportTime) > logRate {
				lastReportTime = time.Now()
				log.Printf("Monitoring: %dmV %dmA", batteryState.VbatmV, batteryState.IbatmA)
			}

			if err := writeCSVState(hardwareState, batteryState, writer); err != nil {
				return err
			}
		}
	}
}

// waitForCellsToBalance leaves the pack idle while its own firmware balances the
// cells, until they are balanced. It fails a pack with a cell below minCellMV, or
// whose cells aren't coming together fast enough (see balanceMonitor).
func (hw *hardware) waitForCellsToBalance(battStateChan chan BatteryStatus, dataDir string, duration int) error {
	log.Println("Waiting for cells to balance.")
	<-battStateChan

	// Disable charging
	if err := hw.setChargeEnable(false); err != nil {
		return fmt.Errorf("setting charge enable: %v", err)
	}

	// Disable CC loads
	if err := hw.setCCLoads(0); err != nil {
		return fmt.Errorf("setting CC loads: %v", err)
	}

	csvCleanup, writer, err := makeStateCSVWriter(dataDir, "balancing")
	if err != nil {
		return err
	}
	defer csvCleanup()

	timeout := time.After(balanceMaxDuration)
	if duration > 0 {
		timeout = time.After(time.Duration(duration) * time.Minute)
	}
	monitor := newBalanceMonitor(time.Now())
	var lastReportTime time.Time
	for {
		select {
		case <-timeout:
			if duration > 0 {
				log.Info("Exiting balancing sequence early for quick test.")
				return nil
			}
			return fmt.Errorf("balance sequence timed out after %s", balanceMaxDuration)
		case <-time.After(time.Minute):
			log.Info("Message taking too long, something is wrong.")
			return errors.New("no more messages from battery")
		case batteryState := <-battStateChan:

			hardwareState := hw.readSensors()
			if err := writeCSVState(hardwareState, batteryState, writer); err != nil {
				return err
			}

			// A cell that's too low fails the pack whether or not it's
			// balancing; one that's balanced but low is no better.
			if err := monitor.add(time.Now(), batteryState); err != nil {
				return err
			}

			// A low cell gets its full count of readings before the pack can
			// pass, even when it's already balanced.
			if !cellsBalancing(batteryState) && !monitor.cellLow() {
				log.Info("All cells are balanced.")
				return nil
			}

			if time.Since(lastReportTime) > logRate {
				lastReportTime = time.Now()
				log.Printf("Balancing: cells %dmV, %dmV, %dmV", batteryState.Cell1mV, batteryState.Cell2mV, batteryState.Cell3mV)
			}
		}
	}
}

func (hw *hardware) runDischargeSeq(battStateChan chan BatteryStatus, dataDir string, filePrefix string, ccLoads int, duration int, fullDischarge bool) error {
	log.Println("Waiting for battery status.")
	<-battStateChan

	// Disable charging
	if err := hw.setChargeEnable(false); err != nil {
		return fmt.Errorf("setting charge enable: %v", err)
	}

	// Enable CC loads
	if err := hw.setCCLoads(ccLoads); err != nil {
		return fmt.Errorf("setting CC loads: %v", err)
	}
	defer func() {
		if err := hw.setCCLoads(0); err != nil {
			log.Errorf("setting CC loads: %v", err)
		}
	}()

	cleanup, writer, err := makeStateCSVWriter(dataDir, filePrefix)
	if err != nil {
		return err
	}
	defer cleanup()

	timeout := time.After(12 * time.Hour)
	if duration > 0 {
		timeout = time.After(time.Duration(duration) * time.Minute)
	}
	var lastReportTime time.Time
	lastVoltageReading := 0.0
	for {
		select {
		case <-timeout:
			if duration > 0 {
				log.Info("Exiting discharge sequence early for quick test.")
				return nil
			}
			return fmt.Errorf("charge sequence timed out after 12 hours")
		case <-time.After(30 * time.Second):
			log.Info("Message taking too long, checking if battery has discharged.")
			if lastVoltageReading < 9.5 {
				log.Info("Battery has discharged, stopping.")
				return nil
			}
		case batteryState := <-battStateChan:

			hardwareState := hw.readSensors()
			if err := writeCSVState(hardwareState, batteryState, writer); err != nil {
				return err
			}

			// If fullDischarge is true, reduce the discharge current as the battery discharges.
			// This is to prevent the battery from turning off too early from a high discharge current.
			if fullDischarge {
				// Reduce the discharge current by 500mA, but don't go below 500mA
				minCellmV := min(batteryState.Cell1mV, batteryState.Cell2mV, batteryState.Cell3mV)
				if minCellmV < 3200 {
					if ccLoads > 1 {
						log.Infof("Cells are getting low (%d, %d, %d), reducing discharge current by 500mA", batteryState.Cell1mV, batteryState.Cell2mV, batteryState.Cell3mV)
						log.Info("Reducing discharge current by 500mA")
						ccLoads -= 1
						if err := hw.setCCLoads(ccLoads); err != nil {
							log.Errorf("setting CC loads: %v", err)
						}
					}

				}
				if hardwareState.dischargeVoltage < 9.3 {
					log.Info("Battery has discharged, stopping.")
					return nil
				}
			}

			if time.Since(lastReportTime) > logRate {
				lastReportTime = time.Now()
				log.Printf("Discharging: %.2fV %.2fA", hardwareState.dischargeVoltage, hardwareState.dischargeCurrent)
			}

			if hardwareState.dischargeVoltage < 1 {
				log.Info("Discharge sequence complete.")
				return nil
			}
		}
	}
}

// Storage sequence tuning. A pack going into storage should sit at 20-30% SOC,
// so the sequence aims for the middle of that window and accepts anything inside it.
const (
	// The pack is charged past the target because the cells read high while the
	// charge current is flowing, so it settles back down once charging stops.
	// If it settles too low the overshoot is stepped up and it is charged again.
	storageChargeOvershoot = 1.0
	storageChargeStep      = 0.2
	storageChargeMaxVolt   = 12.0

	// How long the pack is left with no charge and no load before its voltage
	// is read as the resting voltage.
	storageSettleDuration = 2 * time.Minute

	// CC loads are shed one at a time as the pack hits the target so the
	// discharge finishes at a low current. Stopping from a high current lets the
	// voltage spring back well above the target once the load is removed.
	storageDischargeCCLoads = 4

	// Give up rather than cycling the pack forever if it will not settle.
	storageMaxAttempts = 10

	// How far a cell is allowed to sit outside its share of the pack storage window.
	// The pack voltage on its own can't show a pack that is imbalanced, one cell high
	// and another low, so the cells are checked as well before the pack is accepted.
	storageCellTolerance = 0.05
)

// Cells in a pack, as read by the battery manager.
const cellCount = 3

// CELLBAL1 bits CB1..CB5, set while the BQ76920 is bleeding charge off a cell.
const cellBalanceMask = 0x1F

// balanceBitCells maps the CELLBAL1 bits to the pack's cells. A 3S pack uses
// the BQ76920's VC0-VC1, VC1-VC2 and VC4-VC5 inputs (the battery firmware's
// cellShouldBePopulated), so cell 3 is balanced by CB5, not CB3.
var balanceBitCells = [cellCount]struct {
	bit  byte
	cell string
}{{0x01, "1"}, {0x02, "2"}, {0x10, "3"}}

// balancingCells names the cells being bled, joined with "+", or "" for none.
func balancingCells(batteryState BatteryStatus) string {
	var cells []string
	for _, b := range balanceBitCells {
		if batteryState.BQStat[1]&b.bit != 0 {
			cells = append(cells, b.cell)
		}
	}
	return strings.Join(cells, "+")
}

// cellsBalancing reports whether the BQ76920 is currently balancing any of the cells.
func cellsBalancing(batteryState BatteryStatus) bool {
	return batteryState.BQStat[1]&cellBalanceMask != 0
}

// quickBudget shares a quick test's duration (in minutes) between the parts
// of a step. With no duration it's unlimited: minutesLeft is 0, which the
// sequences read as "no limit", and it's never spent.
type quickBudget struct {
	deadline time.Time
}

func newQuickBudget(duration int) quickBudget {
	if duration <= 0 {
		return quickBudget{}
	}
	return quickBudget{deadline: time.Now().Add(time.Duration(duration) * time.Minute)}
}

func (b quickBudget) spent() bool {
	return !b.deadline.IsZero() && !time.Now().Before(b.deadline)
}

// minutesLeft is what's left, rounded up and at least a minute (0 is "no
// limit" to the sequences, so a nearly spent budget mustn't round down to it).
func (b quickBudget) minutesLeft() int {
	if b.deadline.IsZero() {
		return 0
	}
	return max(1, int(math.Ceil(time.Until(b.deadline).Minutes())))
}

// storageWindowError is runStorageSeq finishing without the pack resting in the
// storage window. Unlike its other errors -- a charge or discharge that timed out,
// the battery going quiet -- nothing went wrong with the test itself: the pack just
// didn't end up where it was aimed. The full test carries on past it and leaves the
// call to the server, which has the readings.
type storageWindowError struct {
	err error
}

func (e storageWindowError) Error() string { return e.err.Error() }

func (e storageWindowError) Unwrap() error { return e.err }

// runStorageSeq leaves the pack resting between socMinVolt and socMaxVolt (the
// 20% and 30% SOC voltages). It charges to storageChargeOvershoot above the
// middle of that window, lets the pack settle, and then either charges to a
// slightly higher target or discharges back down to socMinVolt until the
// settled voltage lands inside the window. A pack that won't settle in the window
// is a storageWindowError.
func (hw *hardware) runStorageSeq(battStateChan chan BatteryStatus, dataDir string, socMinVolt, socMaxVolt float64, duration int) error {
	if socMinVolt >= socMaxVolt {
		return fmt.Errorf("invalid storage window: min voltage %.2fV is not below max voltage %.2fV", socMinVolt, socMaxVolt)
	}

	targetVoltage := (socMinVolt + socMaxVolt) / 2
	chargeTarget := math.Min(targetVoltage+storageChargeOvershoot, storageChargeMaxVolt)

	// Each cell should be sitting at its share of the pack window, give or take.
	cellMinVolt := socMinVolt/cellCount - storageCellTolerance
	cellMaxVolt := socMaxVolt/cellCount + storageCellTolerance

	log.Infof("Running storage sequence, aiming for %.2fV resting (accepting %.2fV to %.2fV, cells %.3fV to %.3fV).",
		targetVoltage, socMinVolt, socMaxVolt, cellMinVolt, cellMaxVolt)

	// For a quick test (duration > 0) the whole step shares one budget of
	// duration minutes: each charge, settle and discharge gets what's left of
	// it, and the step ends once it's spent.
	budget := newQuickBudget(duration)

	if err := hw.runChargeSeq(battStateChan, chargeTarget, dataDir, "storage_charge", budget.minutesLeft()); err != nil {
		return fmt.Errorf("storage charge failed: %v", err)
	}

	for attempt := 1; attempt <= storageMaxAttempts; attempt++ {
		if budget.spent() {
			log.Info("Exiting storage sequence early for quick test.")
			return nil
		}
		batteryState, earlyExit, err := hw.settleAndReadBattery(battStateChan, dataDir, fmt.Sprintf("storage_settle_%d", attempt), budget.minutesLeft())
		if err != nil {
			return err
		}
		if earlyExit { // This is done when the duration was set to run a quick test.
			return nil
		}
		restingVoltage := float64(batteryState.VbatmV) / 1000
		cells := cellVoltages(batteryState)
		log.Infof("Pack settled at %.2fV (cells %s).", restingVoltage, fmtCells(cells))

		switch {
		case restingVoltage < socMinVolt:
			if chargeTarget >= storageChargeMaxVolt {
				return storageWindowError{fmt.Errorf("pack settled at %.2fV, below %.2fV, with the charge target already capped at %.1fV", restingVoltage, socMinVolt, storageChargeMaxVolt)}
			}
			chargeTarget = math.Min(chargeTarget+storageChargeStep, storageChargeMaxVolt)
			log.Infof("Below %.2fV. Charging again to %.2fV.", socMinVolt, chargeTarget)
			if err := hw.runChargeSeq(battStateChan, chargeTarget, dataDir, "storage_charge", budget.minutesLeft()); err != nil {
				return fmt.Errorf("storage charge failed: %v", err)
			}

		case restingVoltage > socMaxVolt:
			log.Infof("Above %.2fV. Discharging to %.2fV.", socMaxVolt, socMinVolt)
			if err := hw.dischargeToVoltage(battStateChan, dataDir, "storage_discharge", socMinVolt, budget.minutesLeft()); err != nil {
				return fmt.Errorf("storage discharge failed: %v", err)
			}

		default:
			// The pack is at a storage voltage. Check the cells got there too, as a
			// pack that only looks right in total shouldn't be put into storage.
			if err := checkCellsInRange(cells, cellMinVolt, cellMaxVolt); err != nil {
				return storageWindowError{fmt.Errorf("pack rested at %.2fV but %v. The pack needs balancing", restingVoltage, err)}
			}
			log.Infof("Storage sequence complete, pack resting at %.2fV.", restingVoltage)
			return nil
		}
	}

	return storageWindowError{fmt.Errorf("pack did not settle between %.2fV and %.2fV after %d attempts", socMinVolt, socMaxVolt, storageMaxAttempts)}
}

// checkStorageState validates that the pack is in the right state to be put into storage
// or transported: the pack and its cells resting in the storage window, and the cells not
// still balancing. It only reads the pack, it never charges or discharges it.
func (hw *hardware) checkStorageState(battStateChan chan BatteryStatus, socMinVolt, socMaxVolt float64) error {
	if socMinVolt >= socMaxVolt {
		return fmt.Errorf("invalid storage window: min voltage %.2fV is not below max voltage %.2fV", socMinVolt, socMaxVolt)
	}

	// Make sure the pack isn't being charged or loaded while it is read, otherwise the
	// voltage would be read higher or lower than the pack is actually sitting at.
	if err := hw.setChargeEnable(false); err != nil {
		return fmt.Errorf("setting charge enable: %v", err)
	}
	if err := hw.setCCLoads(0); err != nil {
		return fmt.Errorf("setting CC loads: %v", err)
	}

	// The first status could have been read before the charger and loads were turned
	// off, so it is discarded and the one after it is used.
	batteryState := BatteryStatus{}
	for range 2 {
		select {
		case batteryState = <-battStateChan:
		case <-time.After(time.Minute):
			return errors.New("no messages from battery")
		}
	}

	packVoltage := float64(batteryState.VbatmV) / 1000
	cells := cellVoltages(batteryState)
	cellMinVolt := socMinVolt/cellCount - storageCellTolerance
	cellMaxVolt := socMaxVolt/cellCount + storageCellTolerance

	log.Infof("Pack is at %.2fV (cells %s).", packVoltage, fmtCells(cells))

	// Report everything that is wrong with the pack, not just the first thing found.
	problems := []string{}
	if packVoltage < socMinVolt || packVoltage > socMaxVolt {
		problems = append(problems, fmt.Sprintf("pack is at %.2fV, outside %.2fV to %.2fV", packVoltage, socMinVolt, socMaxVolt))
	}
	if err := checkCellsInRange(cells, cellMinVolt, cellMaxVolt); err != nil {
		problems = append(problems, err.Error())
	}
	if cellsBalancing(batteryState) {
		problems = append(problems, "the cells are still balancing")
	}
	if len(problems) > 0 {
		return fmt.Errorf("pack is not ready for storage: %s", strings.Join(problems, "; "))
	}

	log.Info("Pack is ready for storage.")
	return nil
}

// settleAndReadBattery turns off the charger and the CC loads, records the pack
// for storageSettleDuration, and returns the last battery status of it.
func (hw *hardware) settleAndReadBattery(battStateChan chan BatteryStatus, dataDir, prefix string, duration int) (BatteryStatus, bool, error) {
	if err := hw.setChargeEnable(false); err != nil {
		return BatteryStatus{}, false, fmt.Errorf("setting charge enable: %v", err)
	}
	if err := hw.setCCLoads(0); err != nil {
		return BatteryStatus{}, false, fmt.Errorf("setting CC loads: %v", err)
	}

	cleanup, writer, err := makeStateCSVWriter(dataDir, prefix)
	if err != nil {
		return BatteryStatus{}, false, err
	}
	defer cleanup()

	timeout := time.After(12 * time.Hour)
	if duration > 0 {
		timeout = time.After(time.Duration(duration) * time.Minute)
	}

	log.Infof("Letting the pack settle for %s.", storageSettleDuration)
	settled := time.After(storageSettleDuration)
	lastState := BatteryStatus{}
	gotState := false
	for {
		select {
		case <-timeout:
			if duration > 0 {
				log.Info("Exiting discharge sequence early for quick test.")
				return lastState, true, nil
			}
			return lastState, false, fmt.Errorf("charge sequence timed out after 12 hours")
		case <-settled:
			if !gotState {
				return BatteryStatus{}, false, errors.New("no battery status received while settling")
			}
			return lastState, false, nil
		case <-time.After(time.Minute):
			log.Info("Message taking too long, something is wrong.")
			return BatteryStatus{}, false, errors.New("no more messages from battery")
		case batteryState := <-battStateChan:
			hardwareState := hw.readSensors()
			if err := writeCSVState(hardwareState, batteryState, writer); err != nil {
				return BatteryStatus{}, false, err
			}
			lastState = batteryState
			gotState = true
		}
	}
}

// cellVoltages returns the voltage of each cell in the pack.
func cellVoltages(batteryState BatteryStatus) [cellCount]float64 {
	return [cellCount]float64{
		float64(batteryState.Cell1mV) / 1000,
		float64(batteryState.Cell2mV) / 1000,
		float64(batteryState.Cell3mV) / 1000,
	}
}

func fmtCells(cells [cellCount]float64) string {
	parts := make([]string, 0, cellCount)
	for _, cell := range cells {
		parts = append(parts, fmt.Sprintf("%.3fV", cell))
	}
	return strings.Join(parts, ", ")
}

// checkCellsInRange returns an error naming any cell outside the given range.
// The pack can rest inside the storage window with the cells out of range, one high and
// another low, which charging or discharging the pack as a whole will not fix.
func checkCellsInRange(cells [cellCount]float64, minVolt, maxVolt float64) error {
	outOfRange := []string{}
	for i, cell := range cells {
		if cell < minVolt || cell > maxVolt {
			outOfRange = append(outOfRange, fmt.Sprintf("cell %d at %.3fV", i+1, cell))
		}
	}
	if len(outOfRange) == 0 {
		return nil
	}
	return fmt.Errorf("%s, outside %.3fV to %.3fV", strings.Join(outOfRange, " and "), minVolt, maxVolt)
}

// dischargeToVoltage discharges the pack down to targetVoltage, shedding CC
// loads as it gets close so the discharge finishes at a low current. This is the
// same tapering idea as the full discharge: ending on a heavy load leaves the
// voltage to spike back up well above the target once the load is removed.
func (hw *hardware) dischargeToVoltage(battStateChan chan BatteryStatus, dataDir, filePrefix string, targetVoltage float64, duration int) error {
	log.Printf("Discharging to %.2fV.", targetVoltage)
	<-battStateChan

	if err := hw.setChargeEnable(false); err != nil {
		return fmt.Errorf("setting charge enable: %v", err)
	}

	ccLoads := storageDischargeCCLoads
	if err := hw.setCCLoads(ccLoads); err != nil {
		return fmt.Errorf("setting CC loads: %v", err)
	}
	defer func() {
		if err := hw.setCCLoads(0); err != nil {
			log.Errorf("setting CC loads: %v", err)
		}
	}()

	cleanup, writer, err := makeStateCSVWriter(dataDir, filePrefix)
	if err != nil {
		return err
	}
	defer cleanup()

	timeout := time.After(12 * time.Hour)
	if duration > 0 {
		timeout = time.After(time.Duration(duration) * time.Minute)
	}
	var lastReportTime time.Time
	for {
		select {
		case <-timeout:
			if duration > 0 {
				log.Info("Exiting discharge sequence early for quick test.")
				return nil
			}
			return fmt.Errorf("discharge to %.2fV timed out after 12 hours", targetVoltage)
		case <-time.After(time.Minute):
			log.Info("Message taking too long, something is wrong.")
			return errors.New("no more messages from battery")
		case batteryState := <-battStateChan:

			hardwareState := hw.readSensors()
			if err := writeCSVState(hardwareState, batteryState, writer); err != nil {
				return err
			}

			packVoltage := float64(batteryState.VbatmV) / 1000

			// Reading the target under load means the resting voltage is still
			// above it by however much the load is pulling the pack down. Shed a
			// load and carry on: the voltage lifts back above the target, and the
			// pack only stops once it reaches the target on the lightest load.
			if packVoltage <= targetVoltage {
				if ccLoads > 1 {
					ccLoads--
					log.Infof("Pack reached %.2fV under load. Reducing discharge current to %.1fA and continuing.", packVoltage, 0.5*float64(ccLoads))
					if err := hw.setCCLoads(ccLoads); err != nil {
						return fmt.Errorf("setting CC loads: %v", err)
					}
				} else {
					log.Infof("Reached %.2fV. Ending discharge.", packVoltage)
					return nil
				}
			}

			if time.Since(lastReportTime) > logRate {
				lastReportTime = time.Now()
				log.Printf("Discharging: %.2fV %.2fA", packVoltage, hardwareState.dischargeCurrent)
			}
		}
	}
}

func writeCSVState(hardwareState *hardwareState, batteryState BatteryStatus, writer *csv.Writer) error {
	tempAHT := float64(batteryState.TempAHTdC) / 10
	tempBQ76920 := float64(batteryState.TempBQ76920dC) / 10
	tempBQ25798 := float64(batteryState.TempBQ25798dC) / 10

	log.Debugf(
		"in=%.0fmV/%.0fmA out=%.0fmV/%.0fmA sense=%.0fmV ccTemp=%.1f°C | "+
			"tempAHT=%.1f°C tempBQ76920=%.1f°C tempBQ25798=%.1f°C | "+
			"cell1=%dmV cell2=%dmV cell3=%dmV vbus=%dmV vbat=%dmV | "+
			"ibus=%dmA ibat=%dmA ibatCC=%dmA | chargingStatus=%s",
		hardwareState.chargeVoltage*1000, hardwareState.chargeCurrent*1000,
		hardwareState.dischargeVoltage*1000, hardwareState.dischargeCurrent*1000,
		hardwareState.senseVoltage*1000, hardwareState.ccLoadTemp,
		tempAHT, tempBQ76920, tempBQ25798,
		batteryState.Cell1mV, batteryState.Cell2mV, batteryState.Cell3mV, batteryState.VbusmV, batteryState.VbatmV,
		batteryState.IbusmA, batteryState.IbatmA, batteryState.IbatCCmA,
		batteryState.chargingStatus,
	)

	row := []string{
		time.Now().Format(time.RFC3339),
		// HAT readings
		fmtF(hardwareState.chargeVoltage * 1000),    // HAT_mV_In
		fmtF(hardwareState.chargeCurrent * 1000),    // HAT_mA_In
		fmtF(hardwareState.dischargeVoltage * 1000), // HAT_mV_Out
		fmtF(hardwareState.dischargeCurrent * 1000), // HAT_mA_Out
		fmtF(hardwareState.senseVoltage * 1000),     // HAT_mV_Sense
		fmtF(hardwareState.ccLoadTemp),              // HAT_CC_Temp
		// Battery readings
		fmtF(tempAHT),                        // tempAHT_C
		fmtF(tempBQ76920),                    // tempBQ76920_C
		fmtF(tempBQ25798),                    // tempBQ25798_C
		fmtI(int(batteryState.Cell1mV)),      // cell1_mV
		fmtI(int(batteryState.Cell2mV)),      // cell2_mV
		fmtI(int(batteryState.Cell3mV)),      // cell3_mV
		fmtI(int(batteryState.VbusmV)),       // vbus_mV
		fmtI(int(batteryState.VbatmV)),       // vbat_mV
		fmtI(int(batteryState.IbusmA)),       // ibus_mA
		fmtI(int(batteryState.IbatmA)),       // ibat_mA
		fmtI(int(batteryState.IbatCCmA)),     // ibatCC_mA
		batteryState.chargingStatus.String(), // chargingStatus
		fmtBool(batteryState.HeaterOn),       // heater_on
		balancingCells(batteryState),         // cellBalancing
	}
	if err := writer.Write(row); err != nil {
		log.Warnf("Writing CSV row: %v", err)
	}
	writer.Flush()
	return nil
}

func makeStateCSVWriter(dataDir, prefix string) (func(), *csv.Writer, error) {
	csvFilename := fmt.Sprintf("%s_%s.csv", prefix, time.Now().Format("2006-01-02_15-04-05"))
	f, err := os.Create(filepath.Join(dataDir, csvFilename))
	if err != nil {
		return nil, nil, fmt.Errorf("creating CSV file: %v", err)
	}

	w := csv.NewWriter(f)

	header := []string{
		"timestamp",

		// Readings from the HAT
		"HAT_mV_In", "HAT_mA_In",
		"HAT_mV_Out", "HAT_mA_Out", "HAT_mV_Sense",
		"HAT_CC_Temp",

		// Readings from the battery
		"tempAHT_C", "tempBQ76920_C", "tempBQ25798_C",
		"cell1_mV", "cell2_mV", "cell3_mV",
		"vbus_mV", "vbat_mV",
		"ibus_mA", "ibat_mA", "ibatCC_mA",
		"chargingStatus", "heater_on",
		// Which cells the battery is bleeding to balance them, e.g. "3", or
		// "" for none.
		"cellBalancing",
	}
	if err := w.Write(header); err != nil {
		return nil, nil, fmt.Errorf("writing CSV header: %v", err)
	}
	w.Flush()

	cleanup := func() {
		w.Flush()
		f.Close()
	}

	return cleanup, w, nil
}

func fmtF(f float64) string {
	return strconv.FormatFloat(f, 'f', 3, 64)
}

func fmtI(i int) string {
	return strconv.Itoa(i)
}

func fmtBool(b bool) string {
	return strconv.FormatBool(b)
}
