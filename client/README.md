# Solar Battery Tester Client

This is the code that will run on a Raspberry Pi with a battery tester HAT.

## Tester instructions

The tester runs though these steps:

### Starting up (Solid Red)

When it starts the tester checks GitHub for a newer release and installs it before testing anything (see [Updates](#updates)). The screen shows "Installing update" while it does; leave it plugged in. It then restarts on the new version.

### Waiting for battery (Solid Blue)

When the tester is ready to run a test the LED will be solid blue. Once a battery is plugged in it will automatically be detected and start running the test sequence.

### Running the Test (Flashing Blue)

This goes though all the test steps for the battery or until it has failed.

### Testing Passed (Flashing Green)

If all the testing finished and it passed it will now flash green.

The battery can be disconnected and a new battery attached for a new test.

The tester will detect the new battery after a few seconds (because the ID will be different) and start the new test right away (flashing blue).

If just disconnecting a battery it will detect the battery was disconnected after about 30 seconds (the tester will wait up to 30 seconds to hear from a battery) and start waiting for a new battery (solid blue)

### Testing Failed (Flashing Red)

If the failed testing for some reason (lost connection to battery, Over Current Protection failed...) it will then start to flash RED.

To test a new battery:

1) Disconnect the failed battery
2) Hold down the button until it changes to blue (about 3 seconds)
3) Now the tester is ready for a new battery to test

## Buttons and screen

There is a single button on the tester, this is for restarting a test after a failed test.

There is a OLED screen that will display the status of the testing and the ID of the battery.

The button is SW2 on GPIO8 (pin 24), pulled up by the Pi and shorted to ground when pressed. The screen is a 0.91" 128x32 SSD1306 (OLED1) on the I2C bus at 0x3C. A tester with no screen fitted still runs, it just logs that there isn't one.

While a test runs the screen shows:

```text
Battery 126
Step 3 of 8
Full charge
Time 1h23m45s
```

the time being how long the current step has been running. A failed test shows the step it stopped at (or "Server checks" if it was the server that failed it) and "Hold button 3s".

## The LED

| | |
| --- | --- |
| solid red | starting up, checking for an update |
| solid blue | waiting for a battery |
| flashing blue | battery found, test running |
| flashing green | the test finished and the server's checks passed |
| flashing red | the test failed, or the server's checks on it failed; hold the button to clear it |

## The test sequence

| Step | Screen | What it does |
| --- | --- | --- |
| 1 | Balancing cells | Leaves the pack idle until its firmware has balanced the cells |
| 2 | Initial discharge | Full discharge, tapering the current at the end |
| 3 | Full charge | Full charge at the maximum rate |
| 4 | Over-current test | Checks the over-current protection trips at 3A |
| 5 | Short circuit test | Checks the short circuit protection trips |
| 6 | Discharge at 2A | Discharges at 2A until under-voltage protection disconnects the pack |
| 7 | Storage charge | Leaves the pack resting at 20-30% SOC |
| 8 | Monitoring | Watches the idle pack for 12 hours |

The tester only stops a test when carrying on would be unsafe or pointless:

- the over-current or short circuit protection test fails,
- the battery stops reporting, or the tester's hardware fails,
- a step times out,
- a cell is below 3.0V while balancing (three readings in a row),
- the cells aren't balancing fast enough (see below).

Everything else -- the capacity, how well the cells match, whether the pack settled in the storage window -- is recorded in the CSVs and left to the server to judge. Its limits can then be changed without updating the testers.

### Balancing

The balancing step is kept as a gate, since capacity readings from a pack that starts out unbalanced would be misleading. The pack balances itself: its firmware bleeds the highest cell through the BQ76920's internal balance FET, one cell at a time, from a 60mV spread down to 30mV. Through the 100Ω filter resistors either side of a cell that's about 12mA, which on a 5P group of 18650s brings the spread down by roughly 0.3-0.6mV an hour.

So rather than a fixed timeout, the tester checks the spread is still coming down. The first hour is ignored while the cells settle; after that the trend of the spread over the last 6 hours has to be falling by at least 0.15mV/h, or the test fails as balancing too slowly. The 6 hour window is needed because the battery reports whole millivolts. The step gives up after 7 days regardless. The numbers are constants at the top of `cmd/solar-battery-tester/balance.go`.

## Test results

When the test is done it will zip the results and upload it to the server to see if the test passed.

The results will have a JSON file `results.json` and multiple `.csv` files.

`results.json`

```json
{
    completed: bool,       // If the test sequence finished.
    ocdPassed: bool,       // If the over current protection passed.
    scdPassed: bool,       // If the short circuit protection passed.
    batteryID: int,        // ID of the battery
    testerName: string,    // Hostname of the RPi that ran the test.
    timestamp: string,     // Timestamp of when the test started, RFC 3339.
    failureReason: string, // Why the sequence stopped. Only on a run that failed.
}
```

This is what the server files the run by: the battery, the tester and the start
time all come out of here, so the zip itself can be called anything. The name
the tester gives it, `Battery_<id>_Tester_<name>_Time_<time>.zip`, is only a
convenience for reading a directory listing.

CSV files:

- `initial_discharge.csv`
- `charge.csv`        // Used to make a graph
- `discharge.csv`     // Used to make a graph
- `storage_charge.csv`
- `monitoring.csv`    // Used to make a graph

## Configuration

Which server the runs go to, and the credentials for it, come from
`/etc/solar-battery-tester/config.toml`. `_release/config.toml.example` is the
annotated version of it:

```toml
[server]
url = "https://battery.example.com"
username = "tester"
password = "hunter2"

[update]
enabled = true   # the default; false stops it installing new releases
```

With no `url` set — or no config file at all — the tester still runs, keeping
its runs in `/var/lib/solar-battery-tester/data` and uploading them at the
start of a later test once one is set. A config file that *is* there but can't
be parsed, or that has a key the tester doesn't know, stops it with an error
rather than leaving it quietly not uploading.

## Updates

Each time the service starts it asks GitHub for the latest release of this repository. If that's newer than what's running, it downloads the `.deb`, checks it against the release's checksums and installs it with `dpkg` (run through `systemd-run` as the `solar-battery-tester-update` unit, so the package restarting the service doesn't interrupt it). The service then restarts on the new version before any battery is tested. No network, or GitHub not answering, just means it tests on the version it has.

A build that isn't a release (a snapshot installed for testing) is never replaced on boot. To install the latest release by hand, over a snapshot too:

```bash
sudo solar-battery-tester update --dry-run   # is there a newer release?
sudo solar-battery-tester update
```

### Running it by hand

Nothing to load first — the tester reads the config file itself:

```bash
sudo solar-battery-tester run-full-test
sudo solar-battery-tester --config ./my-config.toml run-full-test
```
