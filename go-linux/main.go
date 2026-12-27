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
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/sstallion/go-hid"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

const (
	vendorID  uint16 = 0x1038
	productID uint16 = 0x161c

	screenWidth  = 128
	screenHeight = 40

	weatherLat = "YOUR_GPS_LAT" // use your data using google maps
	weatherLon = "YOUR_GPS_LON" // use your data using google maps

	// Reference layout: report ID, command, 640 bitmap bytes, trailing pad.
	reportSize = 643
	commandID  = 0x61
)

type dashboard struct {
	mu sync.RWMutex

	cpuPercent float64
	ramPercent float64

	gpuPercent float64
	gpuTempC   uint
	gpuReady   bool
	gpuStatus  string

	weatherLine1 string
	weatherLine2 string
}

type weatherResponse struct {
	Current struct {
		Temperature float64 `json:"temperature_2m"`
		Humidity    float64 `json:"relative_humidity_2m"`
		Code        int     `json:"weather_code"`
	} `json:"current"`
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	if err := hid.Init(); err != nil {
		log.Fatalf("initialize HID: %v", err)
	}
	defer func() {
		if err := hid.Exit(); err != nil {
			log.Printf("finalize HID: %v", err)
		}
	}()

	dev, err := openOLED()
	if err != nil {
		log.Fatalf("open Apex 5 OLED interface: %v", err)
	}
	defer dev.Close()

	ctx, stop := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stop()

	d := &dashboard{
		weatherLine1: "Weather: fetching",
		weatherLine2: "YOUR_CITY_INFO", // add your own city info
	}

	nvmlReady := initNVML(d)
	if nvmlReady {
		defer func() {
			if ret := nvml.Shutdown(); ret != nvml.SUCCESS {
				log.Printf("NVML shutdown: %s", nvml.ErrorString(ret))
			}
		}()
	}

	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		d.pollStats(ctx)
	}()
	go func() {
		defer workers.Done()
		d.pollWeather(ctx)
	}()

	start := time.Now()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	log.Println("Apex 5 OLED dashboard running. Press Ctrl+C to exit.")

	for {
		select {
		case <-ctx.Done():
			if err := blankDisplay(dev); err != nil {
				log.Printf("blank OLED on exit: %v", err)
			}
			workers.Wait()
			return

		case now := <-ticker.C:
			screen := int(time.Since(start)/(5*time.Second)) % 3
			if err := d.drawScreen(dev, screen, now); err != nil {
				log.Printf("OLED update failed: %v", err)
			}
		}
	}
}

// openOLED enumerates the keyboard's HID interfaces and opens the vendor-defined
// one by path. The path is discovered at runtime, so it doesn't depend on bus
// number or the hidrawN name.
func openOLED() (*hid.Device, error) {
	var candidates []*hid.DeviceInfo

	err := hid.Enumerate(vendorID, productID, func(info *hid.DeviceInfo) error {
		log.Printf(
			"HID candidate path=%q usagePage=%#x usage=%#x interface=%d",
			info.Path,
			info.UsagePage,
			info.Usage,
			info.InterfaceNbr,
		)
		if info.UsagePage >= 0xff00 {
			candidates = append(candidates, info)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("enumerate HID interfaces: %w", err)
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no Apex 5 vendor-defined HID interface found")
	}

	// Prefer the exact usage pair in the supplied reference, then try other
	// vendor-defined interfaces. Only a successful feature write confirms the
	// selected interface and report format.
	sort.SliceStable(candidates, func(i, j int) bool {
		iPreferred := candidates[i].UsagePage == 0xffc0 && candidates[i].Usage == 0x1
		jPreferred := candidates[j].UsagePage == 0xffc0 && candidates[j].Usage == 0x1
		return iPreferred && !jPreferred
	})

	var lastErr error
	for _, info := range candidates {
		dev, openErr := hid.OpenPath(info.Path)
		if openErr != nil {
			log.Printf("open HID path %q: %v", info.Path, openErr)
			lastErr = openErr
			continue
		}
		log.Printf(
			"Selected HID interface path=%q usagePage=%#x usage=%#x",
			info.Path,
			info.UsagePage,
			info.Usage,
		)
		return dev, nil
	}

	return nil, fmt.Errorf("could not open any vendor-defined interface: %w", lastErr)
}

func initNVML(d *dashboard) bool {
	if ret := nvml.Init(); ret != nvml.SUCCESS {
		d.setGPUUnavailable("NVML unavailable")
		log.Printf("NVML init: %s", nvml.ErrorString(ret))
		return false
	}

	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS || count == 0 {
		d.setGPUUnavailable("NVIDIA GPU unavailable")
		if ret != nvml.SUCCESS {
			log.Printf("NVML device count: %s", nvml.ErrorString(ret))
		}
		_ = nvml.Shutdown()
		return false
	}

	return true
}

func (d *dashboard) pollStats(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	update := func() {
		cpuValues, cpuErr := cpu.Percent(0, false)
		memInfo, memErr := mem.VirtualMemory()

		d.mu.Lock()
		if cpuErr == nil && len(cpuValues) > 0 {
			d.cpuPercent = cpuValues[0]
		}
		if memErr == nil && memInfo != nil {
			d.ramPercent = memInfo.UsedPercent
		}
		d.mu.Unlock()

		if cpuErr != nil {
			log.Printf("read CPU stats: %v", cpuErr)
		}
		if memErr != nil {
			log.Printf("read memory stats: %v", memErr)
		}

		d.pollGPU()
	}

	update()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			update()
		}
	}
}

func (d *dashboard) pollGPU() {
	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS || count == 0 {
		d.setGPUUnavailable("GPU unavailable")
		return
	}

	device, ret := nvml.DeviceGetHandleByIndex(0)
	if ret != nvml.SUCCESS {
		d.setGPUUnavailable("GPU handle unavailable")
		return
	}

	rates, ratesRet := nvml.DeviceGetUtilizationRates(device)
	temp, tempRet := nvml.DeviceGetTemperature(device, nvml.TEMPERATURE_GPU)
	if ratesRet != nvml.SUCCESS || tempRet != nvml.SUCCESS {
		d.setGPUUnavailable("GPU stats unavailable")
		return
	}

	d.mu.Lock()
	d.gpuPercent = float64(rates.Gpu)
	d.gpuTempC = uint(temp)
	d.gpuReady = true
	d.gpuStatus = ""
	d.mu.Unlock()
}

func (d *dashboard) setGPUUnavailable(reason string) {
	d.mu.Lock()
	d.gpuReady = false
	d.gpuStatus = reason
	d.mu.Unlock()
}

func (d *dashboard) pollWeather(ctx context.Context) {
	fetch := func() {
		url := fmt.Sprintf(
			"https://api.open-meteo.com/v1/forecast?latitude=%s&longitude=%s&current=temperature_2m,relative_humidity_2m,weather_code&temperature_unit=celsius",
			weatherLat,
			weatherLon,
		)

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			d.setWeather("Weather: request error", "")
			return
		}

		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() == nil {
				d.setWeather("Weather: fetch failed", "")
				log.Printf("fetch weather: %v", err)
			}
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			d.setWeather("Weather: API error", resp.Status)
			return
		}

		var payload weatherResponse
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			d.setWeather("Weather: bad response", "")
			log.Printf("decode weather response: %v", err)
			return
		}

		d.setWeather(
			fmt.Sprintf("%.1f°C %s", payload.Current.Temperature, weatherDescription(payload.Current.Code)),
			fmt.Sprintf("Humidity %.0f%%", payload.Current.Humidity),
		)
	}

	fetch()
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fetch()
		}
	}
}

func (d *dashboard) setWeather(line1, line2 string) {
	d.mu.Lock()
	d.weatherLine1 = line1
	d.weatherLine2 = line2
	d.mu.Unlock()
}

func (d *dashboard) drawScreen(dev *hid.Device, screen int, now time.Time) error {
	img := image.NewGray(image.Rect(0, 0, screenWidth, screenHeight))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: color.Black}, image.Point{}, draw.Src)

	switch screen {
	case 0:
		drawText(img, 2, 16, now.Format("15:04:05"))
		drawText(img, 2, 34, now.Format("Mon | 02/01/2006"))

	case 1:
		d.mu.RLock()
		line1, line2 := d.weatherLine1, d.weatherLine2
		d.mu.RUnlock()
		drawText(img, 2, 14, "Vancouver, BC")
		drawText(img, 2, 27, fitText(line1, 19))
		drawText(img, 2, 38, fitText(line2, 19))

	case 2:
		d.mu.RLock()
		cpuPercent, ramPercent := d.cpuPercent, d.ramPercent
		gpuPercent, gpuTemp, gpuReady, gpuStatus := d.gpuPercent, d.gpuTempC, d.gpuReady, d.gpuStatus
		d.mu.RUnlock()

		drawText(img, 2, 15, fmt.Sprintf("CPU:%.0f%% RAM:%.0f%%", cpuPercent, ramPercent))
		if gpuReady {
			drawText(img, 2, 33, fmt.Sprintf("GPU:%.0f%% @ %dC", gpuPercent, gpuTemp))
		} else if gpuStatus != "" {
			drawText(img, 2, 33, fitText(gpuStatus, 19))
		} else {
			drawText(img, 2, 33, "GPU: waiting")
		}
	}

	return sendFrame(dev, img)
}

func drawText(img *image.Gray, x, baseline int, text string) {
	drawer := font.Drawer{
		Dst:  img,
		Src:  image.NewUniform(color.White),
		Face: basicfont.Face7x13,
		Dot:  fixed.P(x, baseline),
	}
	drawer.DrawString(text)
}

func fitText(text string, maxRunes int) string {
	runes := []rune(text)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return text
}

func sendFrame(dev *hid.Device, img *image.Gray) error {
	report := make([]byte, reportSize)
	report[0] = 0x00
	report[1] = commandID

	const bitmapOffset = 2
	for y := 0; y < screenHeight; y++ {
		for x := 0; x < screenWidth; x++ {
			if img.GrayAt(x, y).Y != 0 {
				bitIndex := y*screenWidth + x
				report[bitmapOffset+bitIndex/8] |= 1 << (7 - uint(bitIndex%8))
			}
		}
	}

	n, err := dev.SendFeatureReport(report)
	if err != nil {
		return fmt.Errorf("send OLED feature report: %w", err)
	}
	if n != len(report) {
		return fmt.Errorf("short OLED feature report: sent %d of %d bytes", n, len(report))
	}
	return nil
}

func blankDisplay(dev *hid.Device) error {
	report := make([]byte, reportSize)
	report[0] = 0x00
	report[1] = commandID

	n, err := dev.SendFeatureReport(report)
	if err != nil {
		return fmt.Errorf("send blank OLED report: %w", err)
	}
	if n != len(report) {
		return fmt.Errorf("short blank report: sent %d of %d bytes", n, len(report))
	}
	return nil
}

func weatherDescription(code int) string {
	switch {
	case code == 0:
		return "Clear"
	case code >= 1 && code <= 3:
		return "Cloudy"
	case code == 45 || code == 48:
		return "Fog"
	case code >= 51 && code <= 67:
		return "Rain"
	case code >= 71 && code <= 77:
		return "Snow"
	case code >= 80 && code <= 82:
		return "Showers"
	case code >= 95:
		return "Storm"
	default:
		return "Weather"
	}
}
