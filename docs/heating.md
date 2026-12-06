# Pool heating

Reference numbers and a method for estimating how long the heat pump takes to bring the
pool to its target. Nothing here is computed by the robot yet; it is the arithmetic to do
by hand (or to build into a service later) from metrics already recorded.

## The pool

| | |
|---|---|
| Shape | Kidney |
| Size | 24 ft long, 17 ft at its widest |
| Depth | 4 ft, uniform |
| Volume | **~9,800 US gal** (~37,000 L) |
| Surface | ~325 ft² (~30 m²) |

The bounding box is 24 × 17 × 4 ft = 1,632 ft³ ≈ 12,200 gal. A kidney fills about 80% of
its box, so ~9,800 gal; depending on how deep the "pinch" is, 9,400–10,000 gal.

At 4 ft deep the pool has a lot of surface for its volume, so evaporation and night-time
losses are large relative to the heat stored.

## Energy

Water takes 4.186 kJ per kg per °C. One US gallon is 3.785 kg, so:

| | Per gallon | Whole pool (9,800 gal) |
|---|---|---|
| Per °C | 0.0044 kWh | **~43 kWh** |
| Per °F | 0.0024 kWh | **~24 kWh** |

## Heat pump output

The heat the unit puts into the water is flow × temperature rise across it:

```
kW ≈ flow_gpm × 0.0631 kg/s per gpm × 4.186 × (outlet_c − inlet_c)
   ≈ 0.264 × flow_gpm × ΔT_c
```

As PromQL (vmui), while the compressor runs:

```promql
0.264 * pool_pump_flow_gpm
  * (heat_pump_outlet_temp_c - heat_pump_inlet_temp_c)
  * heat_pump_compressor_running
```

The heat pump reports temperatures in 0.5 °C steps, so at a 3 °C rise one step is ±17%.
Average over 10–30 minutes rather than reading one sample.

Observed on 2026-11-27, compressor at 62 of 85 Hz, air 28 °C:

| Flow | ΔT | Output |
|---|---|---|
| 20 gpm | ~6.5 °C | ~34 kW |
| 30 gpm | ~3 °C | ~24 kW |

So roughly **25–30 kW**; treat it as a working figure until there are more days of data.

## Estimating time to target

```
hours ≈ (target_c − pool_c) × 43 kWh / (output_kW − loss_kW)
```

- `loss_kW` is not measured yet. A few kW on a calm sunny afternoon; much more at night or
  in wind. Adding ~15–25% to the no-loss time is a reasonable first guess by day.
- Heating only happens while the pool pump runs. If the pump program ends, so does heating.
- The heat pump's `pool_temp_c` is only pool water while water flows. Readings taken with
  the pump off are water that sat in the pipe (often sun-warmed), not the pool.
- The sampler leaves everything alone when the pump is already running, so it does not
  interrupt a heating run.

Worked example, 2026-11-27 11:37: pool 30 °C, target 32.2 °C, ~24 kW at 30 gpm.
2.2 × 43 ≈ 95 kWh → ~4 h without losses, ~4.5–5 h with them → about 16:00 local.

## Does a higher target heat faster?

Somewhat, and less efficiently. The unit is an inverter: it picks compressor speed from
how far the water is below target. With a 2.2 °C gap it ran at 62 of 85 Hz; a bigger gap
may push it toward 85 Hz (up to ~30% more output; not yet confirmed on this unit), at a
lower COP and with overshoot unless the target is set back. Running the pump longer, and
heating in the warm afternoon when the COP is best, usually matters more.

## Controlling heating energy

The `thermostat` service (README, "Pool thermostat") keeps the heat pump's target (HPTT)
high and stops the pump once the pool reaches PTT. Energy is then set by pump run time.

Flow: the heat pump's output is set by its compressor, not the flow. Above what its flow
switch needs, more flow mostly lowers ΔT. Observed (2026-11-27/28):

| Program | Speed | Flow | Pump power |
|---|---|---|---|
| `Gorai` | 32.5% | 30 gpm | ~110 W (was 19%/20 gpm until 2026-12-06: too little for the heat pump's flow switch, samples timed out) |
| `Afternoon20` | 32.5% | 30 gpm | ~110 W |
| `External 1` | 40% | 35.3 gpm | ~160 W |
| Priming | 97–100% | 66–72 gpm | ~1,050 W |

30–35 gpm is the useful range for heating; pump power rises roughly with the cube of speed.

## Next

- Measure the actual rate: `sample_pool_temp_c` rise per hour against the output above,
  over several days, gives `loss_kW` by time of day.
- Then an ETA could be published on the bus and shown in `pool-watch`.
