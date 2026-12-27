# oledv3-rust

A Rust dashboard for the SteelSeries Apex 5 OLED. Before building, update the location settings in `src/main.rs`:

- Change `LATITUDE` and `LONGITUDE` (line 28 and 29) to your location’s coordinates.
- Change `weather_line2` (line 53) to the city name you want displayed.

## Build

From the project directory, run:

```bash
cargo build --release
```

This binary also needs udev rules to run without root permissions. Please refer to [go-linux/udev-rules.md](../go-linux/udev-rules.md)
