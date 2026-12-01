#!.venv/bin/python
"""Plot a solar-battery-tester run from a CSV file or a results zip.

The CSV columns are those written by makeStateCSVWriter() in hardware.go.

The plot layout depends on the run profile:
    balance:    Temps / Cell voltages / Cell spread / % of time each cell bled
    initial_discharge: as discharge, without checks (the pack as it arrived)
    discharge:  Temps / Discharge current / Pack voltage / Cell voltages
    storage:    Temps / Current / Pack voltage / Cell voltages, against the
                storage window, shaded by charge / settle / discharge
    charge:     Temps / Charge current (with phases) / Pack+Vbus / Cell voltages
    monitor:    Temps / Pack voltage (split at 6 h) / Cell voltages

The profile is auto-detected from the CSV filename prefix
(balancing_*, initial_discharge_*, storage_*, discharging_*, charging_*,
monitoring_*) or set with --profile.

Given a zip file (as produced for a battery run), the graphs for each step it
has readings for -- balancing, initial discharge, full charge, full discharge,
storage and monitoring, in test order -- are combined into a single
summary.png, three to a row (640x1080 each), saved to an output folder. The
storage graph joins all of the step's storage_* CSVs into one timeline. Pass --profile to instead save just that one profile's graph.

Usage:
    ./plot_results.py discharging_2026-07-02_10-30-00.csv
    ./plot_results.py charging_2026-07-02_10-30-00.csv --save charge.png
    ./plot_results.py results.csv --profile discharge
    ./plot_results.py Battery_118___Time_2026-07-30_16-09-29.zip
    ./plot_results.py results.zip --outdir plots/
"""

import argparse
import os
import sys
import zipfile
from collections import namedtuple

import matplotlib.pyplot as plt
import numpy as np
import pandas as pd
from matplotlib.patches import Patch

PROFILES = ("balance", "initial_discharge", "charge", "discharge", "storage", "monitor")

# Profiles that are only drawn: they have no pass/fail checks of their own, so
# they never change a run's verdict, and a run without one isn't missing anything.
GRAPH_ONLY_PROFILES = ("balance", "initial_discharge", "storage")

TEMP_COLS = ["tempAHT_C", "tempBQ76920_C", "tempBQ25798_C"]
CELL_COLS = ["cell1_mV", "cell2_mV", "cell3_mV"]

# A single pass/fail check against a run's measured value.
Check = namedtuple("Check", ["name", "passed", "measured", "limit"])

# Number of readings averaged for the smoothed trace (and the start/end
# voltages in its legend) on the monitor profile's 6 h+ pack panel.
SMOOTH_WINDOW = 600 # 10 minutes as reading every 10 seconds

# Pass/fail limits used by charge_checks(), discharge_checks() and
# monitor_checks() below. Tune these to adjust what counts as a pass.
CHARGE_MAX_TEMP_C = 50
CHARGE_MAX_DURATION_H = 10
CHARGE_FINAL_PACK_V = 12.3
CHARGE_FINAL_PACK_TOLERANCE_V = 0.1
CHARGE_MAX_CELL_V = 4.15
CHARGE_MIN_CAPACITY_MAH = 11500

DISCHARGE_MAX_TEMP_C = 50
DISCHARGE_MIN_CAPACITY_MAH = 11000
DISCHARGE_MIN_CELL_V = 2.9
DISCHARGE_PACK_SPREAD_THRESHOLD_MV = 10000 # only check cell spread while pack is above this
DISCHARGE_MAX_CELL_SPREAD_MV = 70

MONITOR_MAX_PACK_DROP_MV = 10

# What the tester's balancing step works to (client/cmd/solar-battery-tester/
# balance.go), drawn on the balance graph for reference. The battery firmware
# starts bleeding the highest cell above a 60 mV spread and stops at 30 mV.
BALANCE_START_MV = 60
BALANCE_END_MV = 30
BALANCE_MIN_CELL_MV = 3000
BALANCE_SETTLE_H = 1
BALANCE_RATE_WINDOW_H = 6
BALANCE_MIN_RATE_MV_PER_H = 0.15

# The storage window the tester's step 7 aims for (main.go runTestSteps and
# hardware.go runStorageSeq): 20-30% SOC is 10.2-10.5 V resting, and the step
# aims inside the middle 60% of that so the pack is still in it once settled.
# Each cell should rest at its share of the window, give or take 50 mV.
STORAGE_SOC_MIN_V = 10.2
STORAGE_SOC_MAX_V = 10.5
STORAGE_AIM_MIN_V = STORAGE_SOC_MIN_V + 0.2 * (STORAGE_SOC_MAX_V - STORAGE_SOC_MIN_V)
STORAGE_AIM_MAX_V = STORAGE_SOC_MAX_V - 0.2 * (STORAGE_SOC_MAX_V - STORAGE_SOC_MIN_V)
STORAGE_CELL_TOLERANCE_V = 0.05
STORAGE_CELL_MIN_V = STORAGE_AIM_MIN_V / 3 - STORAGE_CELL_TOLERANCE_V
STORAGE_CELL_MAX_V = STORAGE_AIM_MAX_V / 3 + STORAGE_CELL_TOLERANCE_V

# Background colour for each part of the storage step, by CSV name.
STORAGE_PHASE_COLORS = {"charge": "orange", "settle": "lightgray", "discharge": "skyblue"}

# Combined zip summary image: the graphs three to a row, each 640x1080 (so the
# three graphs of an older run are still one 1920x1080 row).
COMBINED_DPI = 100
COMBINED_GRAPHS_PER_ROW = 3
COMBINED_GRAPH_WIDTH_PX = 640
COMBINED_GRAPH_HEIGHT_PX = 1080

FILENAME_PREFIXES = {
    "balancing": "balance",
    "initial_discharge": "initial_discharge",
    "storage": "storage",
    "discharging": "discharge",
    "charging": "charge",
    "monitoring": "monitor",
}


def detect_profile(csv_path):
    name = os.path.basename(csv_path)
    for prefix, profile in FILENAME_PREFIXES.items():
        if name.startswith(prefix):
            return profile
    return None


def discharged_mAh(df, t):
    """Capacity drawn from the pack: -HAT_mA_Out integrated over time."""
    hours = (t - t.iloc[0]).dt.total_seconds() / 3600
    return np.trapezoid(-df["HAT_mA_Out"], x=hours)


def charged_mAh(df, t):
    """Capacity into the pack: ibat_mA integrated over time."""
    hours = (t - t.iloc[0]).dt.total_seconds() / 3600
    return np.trapezoid(df["ibat_mA"], x=hours)


def monitor_pack_drift_mV(df, t):
    """6 h+ pack voltage change (end - start), smoothed over SMOOTH_WINDOW
    readings at each end; None if there's no data past 6 h.
    """
    early = t <= t.iloc[0] + pd.Timedelta(hours=6)
    if early.all():
        return None
    v = df.loc[~early, "vbat_mV"] / 1000
    start_v = v.iloc[:SMOOTH_WINDOW].mean()
    end_v = v.iloc[-SMOOTH_WINDOW:].mean()
    return (end_v - start_v) * 1000


def charge_checks(df, t, capacity):
    max_temp = df[TEMP_COLS].max().max()
    duration_h = (t.iloc[-1] - t.iloc[0]).total_seconds() / 3600
    final_pack_v = df["vbat_mV"].iloc[-1] / 1000
    max_cell_v = df[CELL_COLS].max().max() / 1000
    return [
        Check("Max temp", max_temp <= CHARGE_MAX_TEMP_C,
              f"{max_temp:.1f} °C", f"<= {CHARGE_MAX_TEMP_C} °C"),
        Check("Charge duration", duration_h <= CHARGE_MAX_DURATION_H,
              f"{duration_h:.2f} h", f"<= {CHARGE_MAX_DURATION_H} h"),
        Check("Final pack voltage",
              abs(final_pack_v - CHARGE_FINAL_PACK_V) <= CHARGE_FINAL_PACK_TOLERANCE_V,
              f"{final_pack_v:.3f} V",
              f"{CHARGE_FINAL_PACK_V} ± {CHARGE_FINAL_PACK_TOLERANCE_V} V"),
        Check("Max cell voltage", max_cell_v <= CHARGE_MAX_CELL_V,
              f"{max_cell_v:.3f} V", f"<= {CHARGE_MAX_CELL_V} V"),
        Check("Charged capacity", capacity >= CHARGE_MIN_CAPACITY_MAH,
              f"{capacity:.0f} mAh", f">= {CHARGE_MIN_CAPACITY_MAH} mAh"),
    ]


def discharge_checks(df, t, capacity):
    max_temp = df[TEMP_COLS].max().max()
    min_cell_v = df[CELL_COLS].min().min() / 1000

    above_threshold = df["vbat_mV"] > DISCHARGE_PACK_SPREAD_THRESHOLD_MV
    pack_v_label = DISCHARGE_PACK_SPREAD_THRESHOLD_MV / 1000
    if above_threshold.any():
        spread_mV = (df.loc[above_threshold, CELL_COLS].max(axis=1)
                     - df.loc[above_threshold, CELL_COLS].min(axis=1))
        max_spread = spread_mV.max()
        spread_check = Check(f"Cell spread (pack > {pack_v_label} V)",
                             max_spread <= DISCHARGE_MAX_CELL_SPREAD_MV,
                             f"{max_spread:.0f} mV",
                             f"<= {DISCHARGE_MAX_CELL_SPREAD_MV} mV")
    else:
        spread_check = Check(f"Cell spread (pack > {pack_v_label} V)", True,
                             f"n/a (pack never > {pack_v_label} V)",
                             f"<= {DISCHARGE_MAX_CELL_SPREAD_MV} mV")

    return [
        Check("Max temp", max_temp <= DISCHARGE_MAX_TEMP_C,
              f"{max_temp:.1f} °C", f"<= {DISCHARGE_MAX_TEMP_C} °C"),
        Check("Discharged capacity", capacity >= DISCHARGE_MIN_CAPACITY_MAH,
              f"{capacity:.0f} mAh", f">= {DISCHARGE_MIN_CAPACITY_MAH} mAh"),
        Check("Min cell voltage", min_cell_v >= DISCHARGE_MIN_CELL_V,
              f"{min_cell_v:.3f} V", f">= {DISCHARGE_MIN_CELL_V} V"),
        spread_check,
    ]


def monitor_checks(delta_mV):
    """delta_mV: 6h+ pack voltage change (end - start); None if no 6 h+ data."""
    limit = f"drop <= {MONITOR_MAX_PACK_DROP_MV} mV"
    if delta_mV is None:
        return [Check("Pack drift (6 h+)", False, "no data after 6 h", limit)]
    return [Check("Pack drift (6 h+)", delta_mV >= -MONITOR_MAX_PACK_DROP_MV,
                  f"{delta_mV:+.1f} mV", limit)]


def add_checks_axis(fig, gs, row):
    """A row reserved for render_checks(), kept separate from any data panel."""
    ax = fig.add_subplot(gs[row])
    ax.set_xticks([])
    ax.set_yticks([])
    for spine in ax.spines.values():
        spine.set_visible(False)
    return ax


def render_checks(ax, checks):
    """Fill a dedicated checks axis (see add_checks_axis()) with a pass/fail
    summary, and print the same to stdout.

    Returns whether all checks passed.
    """
    overall_pass = all(c.passed for c in checks)
    lines = [f"{'PASS' if c.passed else 'FAIL'}  {c.name}: {c.measured} (limit {c.limit})"
             for c in checks]
    text = "\n".join(lines)
    ax.set_facecolor("honeydew" if overall_pass else "mistyrose")
    ax.text(0.01, 0.5, text, transform=ax.transAxes, fontsize=8,
            family="monospace", va="center", ha="left")

    print(f"{'PASS' if overall_pass else 'FAIL'}:")
    for line in lines:
        print(f"  {line}")

    return overall_pass


def render_info(ax, lines):
    """Fill a checks axis with a plain summary, for graphs that aren't
    pass/fail, and print the same to stdout."""
    text = "\n".join(lines)
    ax.set_facecolor("aliceblue")
    ax.text(0.01, 0.5, text, transform=ax.transAxes, fontsize=8,
            family="monospace", va="center", ha="left")
    print(text)


def shade_failures(ax, t, mask, color="red", alpha=0.15):
    """Shade the x-regions of ax where a failure mask (aligned with t) is True."""
    mask = np.asarray(mask, dtype=bool)
    if not mask.any():
        return
    idx = np.flatnonzero(mask)
    breaks = np.flatnonzero(np.diff(idx) != 1)
    starts = np.concatenate(([0], breaks + 1))
    ends = np.concatenate((breaks, [len(idx) - 1]))
    for s, e in zip(starts, ends):
        ax.axvspan(t.iloc[idx[s]], t.iloc[idx[e]], color=color, alpha=alpha, zorder=0)


def shade_panel(ax, color="#ffe0e0"):
    """Tint a whole panel's background, for failures with no specific x-location."""
    ax.set_facecolor(color)


def temps_panel(ax, df, t):
    """Internal temperatures (°C) with 0/60 °C limit lines.

    Shades periods where the battery manager's trace heater was on (older
    CSVs without a heater_on column just skip the shading).
    """
    for col, label in zip(TEMP_COLS, ["AHT", "BQ76920", "BQ25798"]):
        ax.plot(t, df[col], label=label)
    ax.set_ylim(-5, 65)
    ax.axhline(0, color="red", linewidth=1)
    ax.axhline(60, color="red", linewidth=1)

    handles, labels = ax.get_legend_handles_labels()
    if "heater_on" in df.columns:
        shade_failures(ax, t, df["heater_on"], color="orange", alpha=0.2)
        if df["heater_on"].any():
            handles.append(Patch(facecolor="orange", alpha=0.2))
            labels.append("Heater on")

    ax.set_ylabel("Temp (°C)")
    ax.legend(handles, labels, loc="upper right", fontsize=8)
    ax.grid(True, alpha=0.3)


def pack_panel(ax, df, t, autorange=False):
    """Pack voltage (mV -> V) with 9 V limit line."""
    ax.plot(t, df["vbat_mV"] / 1000, label="Vbat")
    if not autorange:
        ax.set_ylim(8, 13)
        ax.axhline(9, color="red", linewidth=1)
    ax.set_ylabel("Pack (V)")
    ax.legend(loc="upper right", fontsize=8)
    ax.grid(True, alpha=0.3)


def cells_panel(ax, df, t, autorange=False):
    """Cell voltages (mV -> V) with 3 V limit line."""
    for cell in ("cell1_mV", "cell2_mV", "cell3_mV"):
        ax.plot(t, df[cell] / 1000, label=cell.split("_")[0])
    if not autorange:
        ax.set_ylim(2.8, 4.2)
        ax.axhline(3, color="red", linewidth=1)
    ax.set_ylabel("Cell (V)")
    ax.legend(loc="upper right", fontsize=8)
    ax.grid(True, alpha=0.3)


def plot_discharge(df, t, title, fig=None, checked=True):
    """Discharge run: constant-current discharge through the HAT.

    With checked=False (the initial discharge) the same graph is drawn with a
    summary in place of the pass/fail checks and no failure shading: it shows
    the pack as it arrived, which isn't held to any limit.
    """
    capacity = discharged_mAh(df, t)
    print(f"Discharged capacity: {capacity:.0f} mAh")

    if fig is None:
        fig = plt.figure(figsize=(12, 13.8))
    gs = fig.add_gridspec(6, 1, height_ratios=[0.45, 1, 1, 1, 1, 1])
    ax_checks = add_checks_axis(fig, gs, 0)
    ax_temp = fig.add_subplot(gs[1])
    ax_i = fig.add_subplot(gs[2], sharex=ax_temp)
    ax_pack = fig.add_subplot(gs[3], sharex=ax_temp)
    ax_cell = fig.add_subplot(gs[4], sharex=ax_temp)
    ax_dev = fig.add_subplot(gs[5], sharex=ax_temp)

    temps_panel(ax_temp, df, t)
    if checked:
        shade_failures(ax_temp, t, df[TEMP_COLS].max(axis=1) > DISCHARGE_MAX_TEMP_C)

    # --- Discharge current (mA -> A, flipped so discharge is positive) ---
    ax_i.plot(t, -df["HAT_mA_Out"] / 1000, label="HAT out")
    ax_i.set_ylim(-0.2, 2.2)
    ax_i.set_ylabel("Discharge (A)")
    ax_i.legend(loc="upper right", fontsize=8)
    ax_i.grid(True, alpha=0.3)
    if checked and capacity < DISCHARGE_MIN_CAPACITY_MAH:
        shade_panel(ax_i)

    pack_panel(ax_pack, df, t)
    cells_panel(ax_cell, df, t)
    if checked:
        shade_failures(ax_cell, t, df[CELL_COLS].min(axis=1) / 1000 < DISCHARGE_MIN_CELL_V)

    # --- Cell deviation from the average cell voltage (mV) ---
    # Beyond +/-75 mV the imbalance is not acceptable.
    cells = ["cell1_mV", "cell2_mV", "cell3_mV"]
    avg = df[cells].mean(axis=1)
    dev = df[cells].sub(avg, axis=0)
    for cell in cells:
        ax_dev.plot(t, dev[cell], label=cell.split("_")[0])
    ax_dev.axhline(0, color="gray", linewidth=1)
    ax_dev.axhline(75, color="red", linewidth=1)
    ax_dev.axhline(-75, color="red", linewidth=1)
    ax_dev.set_ylim(min(-85, dev.min().min() - 5), max(85, dev.max().max() + 5))
    ax_dev.set_ylabel("Cell - avg (mV)")
    ax_dev.set_xlabel("Time")
    ax_dev.legend(loc="upper right", fontsize=8)
    ax_dev.grid(True, alpha=0.3)

    # Cell spread while pack > threshold, matching discharge_checks()'s spread check.
    above_threshold = df["vbat_mV"] > DISCHARGE_PACK_SPREAD_THRESHOLD_MV
    spread_mV = df[cells].max(axis=1) - df[cells].min(axis=1)
    if not checked:
        duration_h = (t.iloc[-1] - t.iloc[0]).total_seconds() / 3600
        render_info(ax_checks, [
            f"Duration: {duration_h:.2f} h",
            f"Discharged: {capacity:.0f} mAh (what the pack held on arrival)",
            f"Pack: {df['vbat_mV'].iloc[0] / 1000:.3f} -> {df['vbat_mV'].iloc[-1] / 1000:.3f} V",
            f"Lowest cell: {df[CELL_COLS].min().min():.0f} mV, "
            f"max spread {spread_mV.max():.0f} mV",
            f"Max temp: {df[TEMP_COLS].max().max():.1f} °C",
        ])
        fig.suptitle(f"{title}  —  {capacity:.0f} mAh")
        fig.autofmt_xdate()
        return fig
    shade_failures(ax_dev, t, above_threshold & (spread_mV > DISCHARGE_MAX_CELL_SPREAD_MV))

    overall_pass = render_checks(ax_checks, discharge_checks(df, t, capacity))
    status = "PASS" if overall_pass else "FAIL"
    fig.suptitle(f"{title}  —  {capacity:.0f} mAh  [{status}]",
                color="darkgreen" if overall_pass else "darkred")

    fig.autofmt_xdate()
    return fig


def plot_monitor(df, t, title, fig=None):
    """Monitoring run: cells resting, watching how they settle.

    The pack voltage is split into two panels (first 6 hours / the rest) so
    each can auto-range: the initial settling would otherwise swamp the slow
    drift that follows. Those two panels have their own time axes, so only
    the temp/cell panels share an x-axis.
    """
    if fig is None:
        fig = plt.figure(figsize=(12, 11.8))
    gs = fig.add_gridspec(5, 1, height_ratios=[0.4, 1, 1, 1, 1])
    ax_checks = add_checks_axis(fig, gs, 0)
    ax_temp = fig.add_subplot(gs[1])
    ax_pack1 = fig.add_subplot(gs[2])
    ax_pack2 = fig.add_subplot(gs[3])
    ax_cell = fig.add_subplot(gs[4], sharex=ax_temp)

    temps_panel(ax_temp, df, t)

    # --- Pack voltage: first 6 hours, then the rest ---
    early = t <= t.iloc[0] + pd.Timedelta(hours=6)
    pack_panel(ax_pack1, df[early], t[early], autorange=True)
    ax_pack1.set_ylabel("Pack 0-6 h (V)")
    delta_mV = monitor_pack_drift_mV(df, t)
    if early.all():
        ax_pack2.text(0.5, 0.5, "no data after 6 h",
                      ha="center", va="center", transform=ax_pack2.transAxes)
        shade_panel(ax_pack2)
    else:
        # Raw reading faded, with a rolling average on top. The legend
        # reports the settled drift: mean of the first SMOOTH_WINDOW
        # readings -> mean of the last SMOOTH_WINDOW.
        v = df.loc[~early, "vbat_mV"] / 1000
        smooth = v.rolling(SMOOTH_WINDOW, center=True, min_periods=1).mean()
        start_v = v.iloc[:SMOOTH_WINDOW].mean()
        end_v = v.iloc[-SMOOTH_WINDOW:].mean()
        ax_pack2.plot(t[~early], v, color="C0", alpha=0.3, label="Vbat raw")
        ax_pack2.plot(t[~early], smooth, color="C0",
                      label=f"Vbat avg: {start_v:.3f} → {end_v:.3f} V "
                            f"({delta_mV:+.0f} mV)")
        ax_pack2.legend(loc="upper right", fontsize=8)
        ax_pack2.grid(True, alpha=0.3)
        if delta_mV < -MONITOR_MAX_PACK_DROP_MV:
            shade_panel(ax_pack2)
    ax_pack2.set_ylabel("Pack 6 h+ (V)")

    cells_panel(ax_cell, df, t, autorange=True)
    ax_cell.set_xlabel("Time")

    # The pack panels have their own time ranges, so format ticks per-axis
    # instead of using fig.autofmt_xdate() (which would hide their labels).
    ax_temp.tick_params(labelbottom=False)
    for ax in (ax_pack1, ax_pack2, ax_cell):
        plt.setp(ax.get_xticklabels(), rotation=30, ha="right")

    overall_pass = render_checks(ax_checks, monitor_checks(delta_mV))
    status = "PASS" if overall_pass else "FAIL"
    fig.suptitle(f"{title}  [{status}]",
                color="darkgreen" if overall_pass else "darkred")

    return fig


# Background shading for the BQ25798 charge phases on the charge profile.
CHARGE_PHASE_COLORS = {
    "notCharging": "lightgray",
    "trickleCharge": "plum",
    "preCharge": "gold",
    "fastChargeCC": "orange",
    "taperChargeCV": "skyblue",
    "topOffTimerActivatedCharging": "khaki",
    "chargeTerminationDone": "lightgreen",
}


def plot_charge(df, t, title, fig=None):
    """Charge run: CC/CV charging via the BQ25798.

    The charge current panel is shaded by chargingStatus so the CC -> CV
    handover and termination are visible at a glance.
    """
    capacity = charged_mAh(df, t)
    print(f"Charged capacity (net into battery): {capacity:.0f} mAh")

    if fig is None:
        fig = plt.figure(figsize=(12, 11.8))
    gs = fig.add_gridspec(5, 1, height_ratios=[0.45, 1, 1, 1, 1])
    ax_checks = add_checks_axis(fig, gs, 0)
    ax_temp = fig.add_subplot(gs[1])
    ax_i = fig.add_subplot(gs[2], sharex=ax_temp)
    ax_v = fig.add_subplot(gs[3], sharex=ax_temp)
    ax_cell = fig.add_subplot(gs[4], sharex=ax_temp)

    temps_panel(ax_temp, df, t)
    shade_failures(ax_temp, t, df[TEMP_COLS].max(axis=1) > CHARGE_MAX_TEMP_C)

    # --- Charge current (mA -> A), with charge phases as background ---
    status = df["chargingStatus"]
    blocks = (status != status.shift()).cumsum()
    seen = {}
    for _, block in df.groupby(blocks):
        phase = block["chargingStatus"].iloc[0]
        color = CHARGE_PHASE_COLORS.get(phase, "mistyrose")
        span = ax_i.axvspan(t[block.index[0]], t[block.index[-1]],
                            color=color, alpha=0.3)
        seen.setdefault(phase, span)
    ax_i.plot(t, df["ibat_mA"] / 1000, label="Ibat")
    ax_i.plot(t, df["HAT_mA_In"] / 1000, label="HAT in")
    ax_i.set_ylim(-0.1, 2.5)
    ax_i.set_ylabel("Charge (A)")
    handles, labels = ax_i.get_legend_handles_labels()
    handles += list(seen.values())
    labels += list(seen.keys())
    ax_i.legend(handles, labels, loc="center right", fontsize=8)
    ax_i.grid(True, alpha=0.3)
    if capacity < CHARGE_MIN_CAPACITY_MAH:
        shade_panel(ax_i)

    # --- Pack and input voltage (mV -> V), 12.6 V = 3s max charge voltage ---
    ax_v.plot(t, df["vbat_mV"] / 1000, label="Vbat")
    ax_v.plot(t, df["vbus_mV"] / 1000, label="Vbus")
    ax_v.set_ylim(8, 13)
    ax_v.axhline(12.6, color="red", linewidth=1)
    ax_v.set_ylabel("Pack (V)")
    ax_v.legend(loc="lower right", fontsize=8)
    ax_v.grid(True, alpha=0.3)
    final_pack_v = df["vbat_mV"].iloc[-1] / 1000
    if abs(final_pack_v - CHARGE_FINAL_PACK_V) > CHARGE_FINAL_PACK_TOLERANCE_V:
        tail_start = int(len(t) * 0.95)
        ax_v.axvspan(t.iloc[tail_start], t.iloc[-1], color="red", alpha=0.15, zorder=0)

    # --- Cell voltages (mV -> V), 4.2 V = max cell voltage ---
    for cell in ("cell1_mV", "cell2_mV", "cell3_mV"):
        ax_cell.plot(t, df[cell] / 1000, label=cell.split("_")[0])
    ax_cell.set_ylim(2.8, 4.3)
    ax_cell.axhline(4.2, color="red", linewidth=1)
    ax_cell.set_ylabel("Cell (V)")
    ax_cell.set_xlabel("Time")
    ax_cell.legend(loc="lower right", fontsize=8)
    ax_cell.grid(True, alpha=0.3)
    shade_failures(ax_cell, t, df[CELL_COLS].max(axis=1) / 1000 > CHARGE_MAX_CELL_V)

    duration_h = (t.iloc[-1] - t.iloc[0]).total_seconds() / 3600
    if duration_h > CHARGE_MAX_DURATION_H:
        cutoff = t.iloc[0] + pd.Timedelta(hours=CHARGE_MAX_DURATION_H)
        for ax in (ax_temp, ax_i, ax_v, ax_cell):
            ax.axvspan(cutoff, t.iloc[-1], color="red", alpha=0.12, zorder=0)

    overall_pass = render_checks(ax_checks, charge_checks(df, t, capacity))
    check_status = "PASS" if overall_pass else "FAIL"
    fig.suptitle(f"{title}  —  {capacity:.0f} mAh  [{check_status}]",
                color="darkgreen" if overall_pass else "darkred")

    fig.autofmt_xdate()
    return fig


# The cell colours on the cells panel (matplotlib's C0/C1/C2), reused to shade
# which cell was being bled.
CELL_COLORS = {"1": "C0", "2": "C1", "3": "C2"}


def balance_rate_mV_per_h(df, t):
    """How fast the cell spread fell over the tester's rate window, in mV/h
    (positive = coming together), from readings after the settling hour.

    Returns (rate, hours of readings it's from), or (None, 0) with too few.
    """
    settled = t >= t.iloc[0] + pd.Timedelta(hours=BALANCE_SETTLE_H)
    window = t >= t.iloc[-1] - pd.Timedelta(hours=BALANCE_RATE_WINDOW_H)
    use = settled & window
    if use.sum() < 2:
        return None, 0
    hours = (t[use] - t[use].iloc[0]).dt.total_seconds() / 3600
    spread = df.loc[use, CELL_COLS].max(axis=1) - df.loc[use, CELL_COLS].min(axis=1)
    if hours.iloc[-1] <= 0:
        return None, 0
    slope = np.polyfit(hours, spread, 1)[0]
    return -slope, hours.iloc[-1]


def balance_info(df, t):
    """What the balance graph reports. Not pass/fail: the tester has already
    stopped a pack that couldn't balance, and the server judges the rest."""
    spread = df[CELL_COLS].max(axis=1) - df[CELL_COLS].min(axis=1)
    duration_h = (t.iloc[-1] - t.iloc[0]).total_seconds() / 3600
    lines = [
        f"Duration: {duration_h:.2f} h",
        f"Cell spread: {spread.iloc[0]:.0f} -> {spread.iloc[-1]:.0f} mV "
        f"(firmware balances {BALANCE_START_MV} -> {BALANCE_END_MV} mV)",
        f"Lowest cell: {df[CELL_COLS].min().min():.0f} mV "
        f"(tester stops below {BALANCE_MIN_CELL_MV} mV)",
    ]
    rate, hours = balance_rate_mV_per_h(df, t)
    if rate is None:
        lines.append(f"Spread trend: under {BALANCE_SETTLE_H} h of settled readings")
    else:
        trend = f"falling {rate:.2f}" if rate >= 0 else f"rising {-rate:.2f}"
        lines.append(f"Spread trend: {trend} mV/h over the last {hours:.1f} h "
                     f"(tester needs >= {BALANCE_MIN_RATE_MV_PER_H} mV/h "
                     f"over {BALANCE_RATE_WINDOW_H} h)")
    if "cellBalancing" in df.columns:
        bleeding = df["cellBalancing"]
        total = len(df)
        parts = [f"cell {c} {100 * (bleeding.str.contains(c)).sum() / total:.0f}%"
                 for c in CELL_COLORS]
        lines.append("Time being bled: " + ", ".join(parts))
    return lines


def plot_balance(df, t, title, fig=None):
    """Balancing run: the pack idle while its firmware bleeds the high cell.

    Graph only -- there are no pass/fail checks. Newer CSVs record which cell
    the firmware is bleeding; the bottom panel shows how much of each 10 minutes
    each cell was bled, in that cell's colour (the firmware swaps between high
    cells every few seconds, so a per-reading view is just noise).
    """
    has_bleed = "cellBalancing" in df.columns
    if fig is None:
        fig = plt.figure(figsize=(12, 11.8 if has_bleed else 9.8))
    ratios = [0.45, 1, 1, 1] + ([0.7] if has_bleed else [])
    gs = fig.add_gridspec(len(ratios), 1, height_ratios=ratios)
    ax_info = add_checks_axis(fig, gs, 0)
    ax_temp = fig.add_subplot(gs[1])
    ax_cell = fig.add_subplot(gs[2], sharex=ax_temp)
    ax_spread = fig.add_subplot(gs[3], sharex=ax_temp)

    temps_panel(ax_temp, df, t)

    cells_panel(ax_cell, df, t, autorange=True)
    # The tester's 3 V floor only when a cell gets near it, so it doesn't
    # squash a healthy pack's cells into a sliver at the top.
    if df[CELL_COLS].min().min() < BALANCE_MIN_CELL_MV + 300:
        ax_cell.axhline(BALANCE_MIN_CELL_MV / 1000, color="red", linewidth=1)
        shade_failures(ax_cell, t, df[CELL_COLS].min(axis=1) < BALANCE_MIN_CELL_MV)

    # --- Cell spread (max - min, mV), with what the firmware works between ---
    spread = df[CELL_COLS].max(axis=1) - df[CELL_COLS].min(axis=1)
    ax_spread.plot(t, spread, color="black", label="Spread")
    ax_spread.axhline(BALANCE_START_MV, color="gray", linestyle="--", linewidth=1)
    ax_spread.axhline(BALANCE_END_MV, color="gray", linestyle=":", linewidth=1)
    ax_spread.set_ylim(0, max(BALANCE_START_MV + 10, spread.max() * 1.1))
    ax_spread.set_ylabel("Spread (mV)")
    ax_spread.legend(loc="upper right", fontsize=8)
    ax_spread.grid(True, alpha=0.3)
    ax_last = ax_spread

    if has_bleed:
        ax_bleed = fig.add_subplot(gs[4], sharex=ax_temp)
        for cell, color in CELL_COLORS.items():
            bled = df["cellBalancing"].str.contains(cell).astype(float)
            pct = 100 * bled.rolling(SMOOTH_WINDOW // 10, min_periods=1).mean()
            ax_bleed.plot(t, pct, color=color, label=f"cell{cell}")
        ax_bleed.set_ylim(-5, 105)
        ax_bleed.set_ylabel("Bled (% of 10 min)")
        ax_bleed.legend(loc="upper right", fontsize=8)
        ax_bleed.grid(True, alpha=0.3)
        ax_last = ax_bleed
    ax_last.set_xlabel("Time")

    # A pack that's already balanced passes on its first reading or two, which
    # would otherwise be invisible dots on a time axis years wide.
    if len(df) < 10:
        for ax in (ax_temp, ax_cell, ax_spread):
            for line in ax.get_lines():
                if len(line.get_xdata()) == len(df):
                    line.set_marker("o")
        ax_temp.set_xlim(t.iloc[0] - pd.Timedelta(minutes=1), t.iloc[-1] + pd.Timedelta(minutes=1))
        ax_cell.set_ylim(df[CELL_COLS].min().min() / 1000 - 0.02,
                         df[CELL_COLS].max().max() / 1000 + 0.02)

    render_info(ax_info, balance_info(df, t))

    fig.suptitle(title)
    fig.autofmt_xdate()
    return fig


def plot_initial_discharge(df, t, title, fig=None):
    """The first discharge, of the pack as it arrived: graph only."""
    return plot_discharge(df, t, title, fig=fig, checked=False)


def storage_phase(csv_name):
    """Which part of the storage step a storage_* CSV is from."""
    base = os.path.basename(csv_name)
    for phase in STORAGE_PHASE_COLORS:
        if base.startswith(f"storage_{phase}"):
            return phase
    return "settle"


def storage_info(df, t):
    phases = df["phase"]
    # Each settle CSV is one attempt; the readings at the end of the last one
    # are where the pack came to rest.
    attempts = df.loc[phases == "settle", "part"].nunique()
    lines = [f"Duration: {(t.iloc[-1] - t.iloc[0]).total_seconds() / 3600:.2f} h, "
             f"{attempts} settle attempt{'s' if attempts != 1 else ''}"]
    settles = df[phases == "settle"]
    if settles.empty:
        lines.append("Never settled: the step stopped while charging")
        return lines
    last = settles[settles["part"] == settles["part"].iloc[-1]].iloc[-1]
    rest_v = last["vbat_mV"] / 1000
    in_window = STORAGE_SOC_MIN_V <= rest_v <= STORAGE_SOC_MAX_V
    lines.append(f"Rested at {rest_v:.3f} V: {'inside' if in_window else 'OUTSIDE'} "
                 f"{STORAGE_SOC_MIN_V}-{STORAGE_SOC_MAX_V} V "
                 f"(aiming for {STORAGE_AIM_MIN_V:.2f}-{STORAGE_AIM_MAX_V:.2f} V)")
    cells = [last[c] / 1000 for c in CELL_COLS]
    out = [f"cell{i + 1}" for i, v in enumerate(cells)
           if not STORAGE_CELL_MIN_V <= v <= STORAGE_CELL_MAX_V]
    lines.append("Cells: " + ", ".join(f"{v:.3f}" for v in cells) + " V, "
                 + (f"{', '.join(out)} outside" if out else "all inside")
                 + f" {STORAGE_CELL_MIN_V:.3f}-{STORAGE_CELL_MAX_V:.3f} V")
    return lines


def plot_storage(df, t, title, fig=None):
    """Storage step: charged past the window, left to settle, then topped up or
    discharged until it rests in the window. Graph only.

    df is all of the step's storage_* CSVs in order (load_storage_df), with a
    "phase" column (charge / settle / discharge) the background is shaded by.
    """
    if "phase" not in df.columns:
        df = df.assign(phase="settle", part=0)
    if fig is None:
        fig = plt.figure(figsize=(12, 11.8))
    gs = fig.add_gridspec(5, 1, height_ratios=[0.45, 1, 1, 1, 1])
    ax_info = add_checks_axis(fig, gs, 0)
    ax_temp = fig.add_subplot(gs[1])
    ax_i = fig.add_subplot(gs[2], sharex=ax_temp)
    ax_pack = fig.add_subplot(gs[3], sharex=ax_temp)
    ax_cell = fig.add_subplot(gs[4], sharex=ax_temp)

    temps_panel(ax_temp, df, t)

    # --- Current: into the pack positive, drawn by the HAT negative ---
    ax_i.plot(t, df["ibat_mA"] / 1000, label="Ibat")
    ax_i.plot(t, df["HAT_mA_Out"] / 1000, label="HAT out")
    ax_i.set_ylabel("Current (A)")
    ax_i.grid(True, alpha=0.3)

    # --- Pack voltage against the storage window ---
    ax_pack.axhspan(STORAGE_SOC_MIN_V, STORAGE_SOC_MAX_V, color="green", alpha=0.12)
    ax_pack.axhspan(STORAGE_AIM_MIN_V, STORAGE_AIM_MAX_V, color="green", alpha=0.18)
    ax_pack.plot(t, df["vbat_mV"] / 1000, label="Vbat")
    ax_pack.set_ylabel("Pack (V)")
    ax_pack.legend(loc="upper right", fontsize=8)
    ax_pack.grid(True, alpha=0.3)

    # --- Cells against their share of the window ---
    ax_cell.axhspan(STORAGE_CELL_MIN_V, STORAGE_CELL_MAX_V, color="green", alpha=0.15)
    for cell in CELL_COLS:
        ax_cell.plot(t, df[cell] / 1000, label=cell.split("_")[0])
    ax_cell.set_ylabel("Cell (V)")
    ax_cell.set_xlabel("Time")
    ax_cell.legend(loc="upper right", fontsize=8)
    ax_cell.grid(True, alpha=0.3)

    # Background by phase, one span per CSV.
    seen = {}
    for _, part in df.groupby("part", sort=False):
        phase = part["phase"].iloc[0]
        for ax in (ax_i, ax_pack, ax_cell):
            span = ax.axvspan(t[part.index[0]], t[part.index[-1]],
                              color=STORAGE_PHASE_COLORS[phase], alpha=0.15, zorder=0)
        seen.setdefault(phase, span)
    handles, labels = ax_i.get_legend_handles_labels()
    ax_i.legend(handles + list(seen.values()), labels + list(seen.keys()),
                loc="upper right", fontsize=8)

    render_info(ax_info, storage_info(df, t))
    fig.suptitle(title)
    fig.autofmt_xdate()
    return fig


PLOTTERS = {
    "balance": plot_balance,
    "initial_discharge": plot_initial_discharge,
    "storage": plot_storage,
    "discharge": plot_discharge,
    "charge": plot_charge,
    "monitor": plot_monitor,
}

# Files to pull out of a run zip: (substring to match in the CSV's basename,
# profile to plot it with, name used for the output PNG).
ZIP_TARGETS = (
    ("balancing", "balance"),
    ("initial_discharge", "initial_discharge"),
    ("full_charge", "charge"),
    ("full_discharge", "discharge"),
    ("storage_", "storage"),
    ("monitoring", "monitor"),
)

# Profiles drawn from every matching CSV joined in order, not just the first.
MULTI_CSV_PROFILES = ("storage",)


def load_df(fileobj_or_path):
    df = pd.read_csv(fileobj_or_path)
    if df.empty:
        return None
    df["timestamp"] = pd.to_datetime(df["timestamp"])
    if "heater_on" in df.columns:
        # Go's strconv.FormatBool writes lowercase "true"/"false", which pandas
        # doesn't auto-coerce to bool, so normalize explicitly.
        df["heater_on"] = df["heater_on"].astype(str).str.strip().str.lower() == "true"
    if "cellBalancing" in df.columns:
        # Empty means no cell, which pandas otherwise reads as NaN; and a lone
        # cell number would be read as a number.
        df["cellBalancing"] = df["cellBalancing"].fillna("").astype(str).str.replace(".0", "", regex=False)
    return df


def load_storage_df(named_dfs):
    """Join the storage step's CSVs, [(name, df)] in the order they were
    written, into one, tagging each reading with its phase and CSV ("part")."""
    parts = []
    for i, (name, df) in enumerate(named_dfs):
        parts.append(df.assign(phase=storage_phase(name), part=i))
    return pd.concat(parts, ignore_index=True)


def extract_zip_dfs(zf, profiles=None, log=print):
    """The dataframes to plot from a run zip: ({profile: df}, {profile: title})
    in ZIP_TARGETS order, for whichever profiles (default all) it has readings
    for. Shared by this script and the web app so they draw the same thing.
    """
    names = [n for n in zf.namelist() if n.lower().endswith(".csv")]
    dfs, titles = {}, {}
    for needle, profile in ZIP_TARGETS:
        if profiles and profile not in profiles:
            continue
        # The tester names its CSVs <prefix>_<time>.csv, so in name order the
        # storage step's are also in the order they were written... except
        # that a charge, its settle and a discharge have different prefixes.
        # Sorting on the time part puts them back in order.
        matches = [n for n in names if os.path.basename(n).startswith(needle)]
        matches.sort(key=lambda n: os.path.basename(n)[-23:])
        if not matches:
            continue
        if profile not in MULTI_CSV_PROFILES:
            matches = matches[:1]
        loaded = []
        for name in matches:
            with zf.open(name) as f:
                df = load_df(f)
            if df is None:
                log(f"No rows in {name}, skipping")
                continue
            loaded.append((name, df))
        if not loaded:
            continue
        if profile == "storage":
            dfs[profile] = load_storage_df(loaded)
            titles[profile] = f"Storage: {len(loaded)} CSV{'s' if len(loaded) != 1 else ''}"
        else:
            name, dfs[profile] = loaded[0]
            titles[profile] = f"{profile.replace('_', ' ').capitalize()}: {os.path.basename(name)}"
    return dfs, titles


def plot_and_save(df, profile, title, save_path):
    t = df["timestamp"]
    fig = PLOTTERS[profile](df, t, title)
    fig.tight_layout()
    fig.savefig(save_path, dpi=150)
    plt.close(fig)
    print(f"Saved {save_path}")


def plot_combined(dfs, titles, save_path):
    """The run's graphs in one image, three to a row in test order.

    dfs/titles: {profile: df/title}, for whichever profiles were found.
    """
    per_row = COMBINED_GRAPHS_PER_ROW
    rows = -(-len(dfs) // per_row)
    cols = min(len(dfs), per_row) if rows == 1 else per_row
    fig = plt.figure(figsize=(cols * COMBINED_GRAPH_WIDTH_PX / COMBINED_DPI,
                              rows * COMBINED_GRAPH_HEIGHT_PX / COMBINED_DPI),
                     layout="constrained")
    subfigs = np.atleast_1d(fig.subfigures(rows, cols)).ravel()

    for subfig, profile in zip(subfigs, dfs):
        df = dfs[profile]
        PLOTTERS[profile](df, df["timestamp"], titles[profile], fig=subfig)

    fig.savefig(save_path, dpi=COMBINED_DPI)
    plt.close(fig)
    # savefig takes a file object as readily as a path, which is how the web app
    # draws a run it isn't storing. There's no name to report in that case.
    if isinstance(save_path, (str, os.PathLike)):
        print(f"Saved {save_path}")


def zip_run_name(zf, zip_path):
    """Name for the run, e.g. 'Battery_118___Time_2026-07-30_16-09-29'.

    Taken from the zip's single top-level folder if it has one, otherwise
    falls back to the zip's own filename.
    """
    top_levels = {n.split("/")[0] for n in zf.namelist() if "/" in n}
    if len(top_levels) == 1:
        return top_levels.pop()
    return os.path.splitext(os.path.basename(zip_path))[0]


def process_zip(zip_path, outdir, profile_override):
    target_dir = outdir or os.path.dirname(zip_path) or "."

    with zipfile.ZipFile(zip_path) as zf:
        save_dir = os.path.join(target_dir, zip_run_name(zf, zip_path))
        os.makedirs(save_dir, exist_ok=True)

        dfs, titles = extract_zip_dfs(
            zf, [profile_override] if profile_override else None)

    if not dfs:
        sys.exit(f"No matching CSVs found in {zip_path}")

    if profile_override:
        profile = profile_override
        save_path = os.path.join(save_dir, f"{profile}.png")
        plot_and_save(dfs[profile], profile, titles[profile], save_path)
    else:
        save_path = os.path.join(save_dir, "summary.png")
        plot_combined(dfs, titles, save_path)


def process_csv(csv_path, save, profile_override):
    profile = profile_override or detect_profile(csv_path)
    if profile is None:
        sys.exit(f"Cannot detect profile from filename {csv_path!r}; "
                 f"use --profile {{{','.join(PROFILES)}}}")

    df = load_df(csv_path)
    if df is None:
        sys.exit(f"No rows in {csv_path}")

    title = f"{profile.capitalize()}: {csv_path}"
    t = df["timestamp"]
    fig = PLOTTERS[profile](df, t, title)
    fig.tight_layout()

    if save:
        fig.savefig(save, dpi=150)
        print(f"Saved {save}")
    else:
        plt.show()


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("input", help="CSV file, or a run zip, to plot")
    ap.add_argument("--save", metavar="FILE",
                    help="save figure to FILE instead of showing (single CSV only)")
    ap.add_argument("--outdir", metavar="DIR",
                    help="target directory when input is a zip; a folder "
                         "named after the run (battery + time) is created "
                         "inside it and the graphs saved there (default "
                         "target directory: next to the zip)")
    ap.add_argument("--profile", choices=PROFILES,
                    help="run profile (default: detect from filename; for a "
                         "zip, restricts to just that profile's graph)")
    args = ap.parse_args()

    if args.input.lower().endswith(".zip"):
        process_zip(args.input, args.outdir, args.profile)
    else:
        process_csv(args.input, args.save, args.profile)


if __name__ == "__main__":
    main()
