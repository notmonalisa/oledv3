package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/smartcard-go/hid"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
	"golang.org/x/sys/windows"
)

const (
	steelSeriesVID = 0x1038
	devicePID      = 0x161C

	oledWidth  = 128
	oledHeight = 40

	weatherLat = "" //use your own data using google maps
	weatherLon = "" //use your own data using google maps
)

var (
	stateMu sync.RWMutex
	weather = "Fetching..."
	stats   = [2]string{"CPU:N/A RAM:N/A", "GPU:N/A @ N/A"}

	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	getSystemTimes       = kernel32.NewProc("GetSystemTimes")
	globalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")

	previousCPUBusy      uint64
	previousCPUTotal     uint64
	hasPreviousCPUSample bool

	nvmlOnce       sync.Once
	nvmlErr        error
	nvmlDLL        *windows.DLL
	nvmlInitProc   *windows.Proc
	nvmlDeviceProc *windows.Proc
	nvmlUtilProc   *windows.Proc
	nvmlTempProc   *windows.Proc
	nvmlDevice     uintptr
)

type weatherResponse struct {
	Current struct {
		Temperature float64 `json:"temperature_2m"`
		Code        int     `json:"weather_code"`
	} `json:"current"`
}

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

type nvmlUtilization struct {
	GPU    uint32
	Memory uint32
}

func weatherCodeToText(code int) string {
	switch {
	case code == 0:
		return "|| Clear"
	case code >= 1 && code <= 3:
		return "|| Cloudy"
	case code == 45 || code == 48:
		return "|| Fog"
	case code >= 51 && code <= 67:
		return "|| Rain"
	case code >= 71 && code <= 77:
		return "|| Snow"
	case code >= 80 && code <= 82:
		return "|| Showers"
	case code >= 95:
		return "|| Storm"
	default:
		return "|| Mild"
	}
}

func fetchWeather(ctx context.Context) {
	url := "https://api.open-meteo.com/v1/forecast/?latitude=" +
		weatherLat + "&longitude=" + weatherLon +
		"&current=temperature_2m,weather_code"

	result := "Weather Err"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err == nil {
		req.Header.Set("User-Agent", "Go-OLED-Dashboard/1.0")

		client := &http.Client{Timeout: 8 * time.Second}
		resp, requestErr := client.Do(req)
		if requestErr == nil {
			defer resp.Body.Close()

			if resp.StatusCode == http.StatusOK {
				var payload weatherResponse
				if json.NewDecoder(resp.Body).Decode(&payload) == nil {
					result = fmt.Sprintf(
						"%.1f°C %s",
						payload.Current.Temperature,
						weatherCodeToText(payload.Current.Code),
					)
				}
			}
		}
	}

	stateMu.Lock()
	weather = result
	stateMu.Unlock()
}

func filetimeValue(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

func loadNVML() error {
	nvmlOnce.Do(func() {
		windowsDir := os.Getenv("WINDIR")
		if windowsDir == "" {
			windowsDir = `C:\Windows`
		}

		programFiles := os.Getenv("ProgramW6432")
		if programFiles == "" {
			programFiles = os.Getenv("ProgramFiles")
		}

		paths := []string{
			filepath.Join(windowsDir, "System32", "nvml.dll"),
		}
		if programFiles != "" {
			paths = append(paths,
				filepath.Join(programFiles, "NVIDIA Corporation", "NVSMI", "nvml.dll"),
			)
		}

		var loadErr error
		for _, path := range paths {
			nvmlDLL, loadErr = windows.LoadDLL(path)
			if loadErr == nil {
				break
			}
		}
		if nvmlDLL == nil {
			nvmlErr = fmt.Errorf("could not load nvml.dll: %w", loadErr)
			return
		}

		findProc := func(name string) (*windows.Proc, error) {
			proc, err := nvmlDLL.FindProc(name)
			if err != nil {
				return nil, fmt.Errorf("find NVML function %s: %w", name, err)
			}
			return proc, nil
		}

		if nvmlInitProc, nvmlErr = findProc("nvmlInit_v2"); nvmlErr != nil {
			return
		}
		if nvmlDeviceProc, nvmlErr = findProc("nvmlDeviceGetHandleByIndex_v2"); nvmlErr != nil {
			return
		}
		if nvmlUtilProc, nvmlErr = findProc("nvmlDeviceGetUtilizationRates"); nvmlErr != nil {
			return
		}
		if nvmlTempProc, nvmlErr = findProc("nvmlDeviceGetTemperature"); nvmlErr != nil {
			return
		}

		// NVML_SUCCESS is 0.
		if code, _, _ := nvmlInitProc.Call(); code != 0 {
			nvmlErr = fmt.Errorf("nvmlInit_v2 failed with NVML status %d", code)
			return
		}

		// Get the handle for NVIDIA GPU index 0.
		if code, _, _ := nvmlDeviceProc.Call(
			0,
			uintptr(unsafe.Pointer(&nvmlDevice)),
		); code != 0 {
			nvmlErr = fmt.Errorf(
				"NVML could not get GPU 0 handle: status %d",
				code,
			)
		}
	})

	return nvmlErr
}

func readNVIDIAMetrics() (utilization, temperature string) {
	utilization, temperature = "N/A", "N/A"

	if err := loadNVML(); err != nil {
		log.Printf("NVML unavailable: %v", err)
		return utilization, temperature
	}

	var rates nvmlUtilization
	if code, _, _ := nvmlUtilProc.Call(
		nvmlDevice,
		uintptr(unsafe.Pointer(&rates)),
	); code == 0 {
		utilization = fmt.Sprintf("%d%%", rates.GPU)
	}

	var tempC uint32
	const nvmlTemperatureGPU = 0

	if code, _, _ := nvmlTempProc.Call(
		nvmlDevice,
		nvmlTemperatureGPU,
		uintptr(unsafe.Pointer(&tempC)),
	); code == 0 {
		temperature = fmt.Sprintf("%d°C", tempC)
	}

	return utilization, temperature
}

func pollSystemStats() (string, string) {
	cpuText, ramText := "N/A", "N/A"

	var idle, kernel, user windows.Filetime
	result, _, _ := getSystemTimes.Call(
		uintptr(unsafe.Pointer(&idle)),
		uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)),
	)

	if result != 0 {
		idleTime := filetimeValue(idle)
		kernelTime := filetimeValue(kernel)
		userTime := filetimeValue(user)

		// Kernel time includes idle time.
		total := kernelTime + userTime
		busy := uint64(0)
		if kernelTime >= idleTime {
			busy = (kernelTime - idleTime) + userTime
		}

		if hasPreviousCPUSample &&
			total > previousCPUTotal &&
			busy >= previousCPUBusy {
			pct := 100 * float64(busy-previousCPUBusy) /
				float64(total-previousCPUTotal)
			cpuText = fmt.Sprintf("%.0f%%", pct)
		}

		previousCPUBusy = busy
		previousCPUTotal = total
		hasPreviousCPUSample = true
	}

	mem := memoryStatusEx{
		Length: uint32(unsafe.Sizeof(memoryStatusEx{})),
	}
	result, _, _ = globalMemoryStatusEx.Call(
		uintptr(unsafe.Pointer(&mem)),
	)

	if result != 0 && mem.TotalPhys > 0 && mem.AvailPhys <= mem.TotalPhys {
		used := mem.TotalPhys - mem.AvailPhys
		ramText = fmt.Sprintf(
			"%.0f%%",
			100*float64(used)/float64(mem.TotalPhys),
		)
	}

	gpuText, gpuTemp := readNVIDIAMetrics()

	return "CPU:" + cpuText + " RAM:" + ramText,
		"GPU:" + gpuText + " @ " + gpuTemp
}

func backgroundWorker(ctx context.Context) {
	lastWeather := time.Time{}
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		if time.Since(lastWeather) >= 15*time.Minute {
			fetchWeather(ctx)
			lastWeather = time.Now()
		}

		line1, line2 := pollSystemStats()

		stateMu.Lock()
		stats = [2]string{line1, line2}
		stateMu.Unlock()

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func drawText(img *image.Gray, text string, x, baseline int, face font.Face) {
	for _, r := range text {
		if r == '°' {
			// Draw a tiny circle above the baseline for the degree symbol.
			for _, p := range []image.Point{
				{X: x + 2, Y: baseline - 11},
				{X: x + 1, Y: baseline - 10},
				{X: x + 3, Y: baseline - 10},
				{X: x + 2, Y: baseline - 9},
			} {
				if p.In(img.Bounds()) {
					img.SetGray(p.X, p.Y, color.Gray{Y: 255})
				}
			}
			x += 7
			continue
		}

		d := font.Drawer{
			Dst:  img,
			Src:  image.NewUniform(color.White),
			Face: face,
			Dot:  fixed.P(x, baseline),
		}
		d.DrawString(string(r))

		advance, _ := face.GlyphAdvance(r)
		x += advance.Ceil()
	}
}

func renderAndSend(
	dev hid.FeatureReportDevice,
	line1, line2 string,
	face1, face2 font.Face,
	baseline1, baseline2 int,
) error {
	img := image.NewGray(image.Rect(0, 0, oledWidth, oledHeight))
	draw.Draw(
		img,
		img.Bounds(),
		image.NewUniform(color.Black),
		image.Point{},
		draw.Src,
	)

	drawText(img, line1, 2, baseline1, face1)
	drawText(img, line2, 2, baseline2, face2)

	// Pack monochrome pixels into the report, most-significant bit first.
	report := make([]byte, 3+oledWidth*oledHeight/8)
	report[0] = 0x00 // HID report ID
	report[1] = 0x61 // SteelSeries OLED draw command

	for y := 0; y < oledHeight; y++ {
		for x := 0; x < oledWidth; x++ {
			if img.GrayAt(x, y).Y != 0 {
				offset := 2 + y*(oledWidth/8) + x/8
				report[offset] |= 1 << uint(7-x%8)
			}
		}
	}

	_, err := dev.SendFeatureReport(report)
	return err
}

func openOLED() (hid.FeatureReportDevice, error) {
	devices, err := hid.Enumerate(func(info hid.DeviceInfo) bool {
		return info.VendorID == steelSeriesVID &&
			info.ProductID == devicePID
	})
	if err != nil {
		return nil, fmt.Errorf("enumerate HID devices: %w", err)
	}
	if len(devices) == 0 {
		return nil, fmt.Errorf("SteelSeries Apex 5 not found")
	}

	selected := -1
	for i, info := range devices {
		if info.UsagePage >= 0xFF00 {
			selected = i
			break
		}
	}
	if selected == -1 {
		selected = 0
	}

	info := devices[selected]
	log.Printf(
		"Opening Apex HID path=%q usagePage=%#x usage=%#x featureReportLen=%d hasReportIDs=%t",
		info.Path,
		info.UsagePage,
		info.Usage,
		info.FeatureReportLen,
		info.HasReportIDs,
	)

	dev, err := hid.Open(info.Path)
	if err != nil {
		return nil, fmt.Errorf("open HID device: %w", err)
	}

	featureDev, ok := dev.(hid.FeatureReportDevice)
	if !ok {
		_ = dev.Close()
		return nil, fmt.Errorf("selected HID interface does not support feature reports")
	}

	return featureDev, nil
}

func main() {
	ctx, stop := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stop()

	clockFace := basicfont.Face7x13
	smallFace := basicfont.Face7x13

	dev, err := openOLED()
	if err != nil {
		log.Fatalf("open Apex OLED: %v", err)
	}
	defer dev.Close()

	go backgroundWorker(ctx)
	log.Println("Apex 5 OLED dashboard running. Press Ctrl+C to exit.")

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	tick := 0
	for {
		now := time.Now()
		var err error

		switch (tick / 5) % 3 {
		case 0:
			err = renderAndSend(
				dev,
				now.Format("15:04:05"),
				now.Format("Mon | 02/01/2006"),
				clockFace,
				smallFace,
				19,
				35,
			)

		case 1:
			stateMu.RLock()
			currentWeather := weather
			stateMu.RUnlock()

			err = renderAndSend(
				dev,
				"", //add your own city
				currentWeather,
				smallFace,
				smallFace,
				17,
				34,
			)

		case 2:
			stateMu.RLock()
			currentStats := stats
			stateMu.RUnlock()

			err = renderAndSend(
				dev,
				currentStats[0],
				currentStats[1],
				smallFace,
				smallFace,
				17,
				34,
			)
		}

		if err != nil {
			log.Printf("OLED update failed: %v", err)
		}

		tick++

		select {
		case <-ctx.Done():
			blank := make([]byte, 3+oledWidth*oledHeight/8)
			blank[0], blank[1] = 0x00, 0x61

			if _, err := dev.SendFeatureReport(blank); err != nil {
				log.Printf("clear OLED: %v", err)
			}
			return

		case <-ticker.C:
		}
	}
}
