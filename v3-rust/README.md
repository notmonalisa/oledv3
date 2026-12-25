# SteelSeries Apex OLED Dashboard (Rust)

A lightweight, background Windows utility written in Rust that displays live system information on the **SteelSeries Apex** keyboard's 128×40 OLED screen without requiring SteelSeries GG.

## Features
The OLED cycles through three screens every 5 seconds:
1. **Clock & Date:** Current local time (`HH:MM:SS`) and date (`Day, DD/MM/YYYY`).
2. **Local Weather:** Current temperature and conditions fetched every 15 minutes via the Open-Meteo API.
3. **System Stats:** 
   - **Row 1:** CPU usage % and RAM usage %
   - **Row 2:** NVIDIA GPU usage % and GPU temperature (°C)

---

## Customization (`src/main.rs`)

To customize the location, hardware IDs, or display layout, edit the constants and strings in `src/main.rs`:

### 1. Weather Coordinates
Update the latitude and longitude at the top of `src/main.rs`:
```rust
const WEATHER_LAT: &str = "";
const WEATHER_LON: &str = "";
```

### 2. City Display Name
In `main()`, change the label shown on Screen 1:
```rust
render_and_send(
    &dev,
    &mut buffer,
    "", // <-- Change city display name here
    &w_text,
    ...
);
```

### 3. Screen Rotation Speed
In `main()`, change the divisor (`5` seconds per screen) to adjust how fast screens cycle:
```rust
let screen = (tick_count / 5) % 3;
```

### 4. Keyboard PID (For Other SteelSeries Apex Models)
By default, this targets the **Apex 5** (`0x161C`). If you use another Apex keyboard (e.g., Apex 7 or Apex Pro), update `DEVICE_PID`:
```rust
const STEELSERIES_VID: u16 = 0x1038;
const DEVICE_PID: u16 = 0x161C;
```

---

## How to Build

### Option A: Build Natively on Windows
1. Install Rust via [rustup.rs](https://rustup.rs).
2. Open a terminal in the project folder and build the release binary:
   ```powershell
   cargo build --release
   ```
3. The standalone executable will be located at:
   `target\release\oledv3.exe`

### Option B: Cross-Compile for Windows from WSL / Linux
1. Install the MinGW-w64 cross-compiler and Rust Windows target:
   ```bash
   sudo apt update && sudo apt install -y mingw-w64
   rustup target add x86_64-pc-windows-gnu
   ```
2. Build the release executable:
   ```bash
   cargo build --release --target x86_64-pc-windows-gnu
   ```
3. The standalone executable will be located at:
   `target/x86_64-pc-windows-gnu/release/oledv3.exe`

---

## Running & Auto-Start

- **Silent Execution:** `#![windows_subsystem = "windows"]` is enabled in `src/main.rs`, so double-clicking `oledv3.exe` runs silently in the background with no console window.
- **Run on Windows Startup:** Press `Win + R`, type `shell:startup`, and place a shortcut to `oledv3.exe` inside the Startup folder.
- **Stopping the App:** Open **Task Manager** (`Ctrl + Shift + Esc`), find `oledv3.exe`, and click **End Task** (or run `Stop-Process -Name oledv3` in PowerShell).

---

## Troubleshooting

### Finding Your Keyboard's PID (Other Apex Models)
If you own an Apex 7, Apex Pro, or regional variant with a different Product ID:
1. Open **Device Manager** (`Win + X` -> Device Manager) and expand **Human Interface Devices**.
2. Right-click your SteelSeries HID device -> **Properties** -> **Details** tab.
3. Select **Hardware Ids** from the dropdown. Look for `VID_1038&PID_XXXX` (for example, `0x1612` for Apex 7 or `0x1610` for Apex Pro).
4. Update `DEVICE_PID` in `src/main.rs` and rebuild.

### Screen Flickers or Resets to SteelSeries Logo
- **SteelSeries GG Conflict:** If SteelSeries GG / Engine is running in the background, its OLED apps or idle screen saver may overwrite the display. Close SteelSeries GG or disable OLED apps inside its settings.

### GPU Stats Show `N/A`
- GPU monitoring uses NVIDIA's NVML driver library (`nvml.dll`). Ensure you have standard NVIDIA GeForce/Studio drivers installed. AMD and Intel GPUs will display `N/A` without modifying the polling logic.

### Debugging Silent Errors
Because `#![windows_subsystem = "windows"]` hides console output, temporarily comment out line 1 (`// #![windows_subsystem = "windows"]`) and run the `.exe` from PowerShell or Command Prompt to inspect any HID or network error messages.
