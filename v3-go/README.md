```markdown
# Apex OLED Dashboard

A Windows Go application that displays the time, weather, and system stats on the OLED screen of a SteelSeries Apex keyboard.

## Features

- Clock and date
- Current temperature and a short weather description
- CPU usage and RAM usage, collected through Windows APIs
- NVIDIA GPU utilization and temperature, collected through NVML
- HID feature reports to draw text on the keyboard OLED

The dashboard cycles through the clock, weather, and stats screens. Weather is refreshed every 15 minutes; system stats are sampled every 3 seconds.

## Requirements

- Windows
- Go installed
- A SteelSeries Apex 5 keyboard connected
- The appropriate permissions and drivers to access its HID interface
- An NVIDIA GPU and NVIDIA driver with NVML available for GPU metrics

CPU and RAM readings use Windows APIs and don’t require PowerShell. NVIDIA metrics use NVML directly; the program does not launch `nvidia-smi`. If NVML or a metric is unavailable, the GPU display shows `N/A`.

## Configure for your location and keyboard

Edit the constants near the top of the Go source:

```go
const (
    steelSeriesVID = 0x1038
    devicePID      = 0x161C

    weatherLat = ""
    weatherLon = ""
)
```

### Location

Set `weatherLat` and `weatherLon` to the latitude and longitude for the location whose weather you want displayed. Keep them as quoted strings.
For example, if you change the coordinates to a different city, replace that display text with the city and region you want shown. It's set to blank for now.

### Keyboard VID and PID

`steelSeriesVID` and `devicePID` identify the HID device the program opens. The sample values target the SteelSeries Apex 5:

- VID: `0x1038`
- PID: `0x161C`

If you use a different keyboard or device, replace these with its vendor ID and product ID. Keep the `0x` prefix for hexadecimal values. The program also selects a matching HID interface, preferring one whose usage page is at least `0xFF00`.

The OLED command and report format in this program are specific to the device implementation. Changing VID and PID alone does not make the OLED drawing protocol compatible with another keyboard.

## Build and run

From the project directory, initialize the module if needed and add the dependencies:

```powershell
go mod init oledv3
go get github.com/smartcard-go/hid
go get golang.org/x/image
go get golang.org/x/sys
```

Build and run on Windows:

```powershell
go build -ldflags="-H=windowsgui" -o .\build\oledv3.exe .
```

Press **Ctrl+C** to exit. The program attempts to clear the OLED before closing.

## Troubleshooting

- **Keyboard not found:** Check the USB connection and confirm that the configured VID and PID match the device.
- **HID open or feature-report error:** Check whether another application is controlling the keyboard, and confirm that the selected HID interface supports feature reports.
- **GPU values show `N/A`:** Confirm that an NVIDIA GPU is installed and that the NVIDIA driver is working. The program loads `nvml.dll` from `Windows\System32` or the NVIDIA `NVSMI` folder and currently queries GPU index `0`.
- **Weather shows an error:** Check network access and confirm that the configured latitude and longitude are valid.
- **Text is cut off:** The OLED is only 128 × 40 pixels. Shorten the displayed strings or adjust the font, drawing positions, and baselines.

## Notes

- This program is Windows-specific because it calls Windows APIs and loads NVML as a Windows DLL.
- The first CPU reading may show `N/A`. CPU utilization is calculated from the change between consecutive samples.
- The weather screen uses Celsius. Change the formatting and display text in `fetchWeather` if you want a different unit or presentation.
```
