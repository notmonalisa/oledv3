#![windows_subsystem = "windows"]

use chrono::Local;
use embedded_graphics::{
    mono_font::{
        iso_8859_1::{FONT_6X13, FONT_8X13_BOLD},
        MonoTextStyle,
    },
    pixelcolor::BinaryColor,
    prelude::*,
    text::Text,
};
use hidapi::{HidApi, HidDevice};
use nvml_wrapper::{enum_wrappers::device::TemperatureSensor, Nvml};
use serde::Deserialize;
use std::{
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc, RwLock,
    },
    thread,
    time::{Duration, Instant},
};
use sysinfo::{CpuRefreshKind, MemoryRefreshKind, RefreshKind, System};

// ==========================================
// 1. HARDWARE & APP CONFIGURATION
// ==========================================
const STEELSERIES_VID: u16 = 0x1038;
const DEVICE_PID: u16 = 0x161C; // SteelSeries Apex 5
const TARGET_INTERFACE: i32 = 1; // Interface 1 handles OLED commands
const OLED_WIDTH: usize = 128;
const OLED_HEIGHT: usize = 40;
const PACKET_SIZE: usize = 2 + (OLED_WIDTH * OLED_HEIGHT / 8); // 642 bytes

const WEATHER_LAT: &str = ""; //use your own data using google maps
const WEATHER_LON: &str = ""; // use your own data using google maps

// ==========================================
// 2. THREAD-SAFE SHARED STATE
// ==========================================
struct SharedState {
    weather: String,
    stats_line1: String,
    stats_line2: String,
}

#[derive(Deserialize)]
struct WeatherResponse {
    current: Option<CurrentWeather>,
}

#[derive(Deserialize)]
struct CurrentWeather {
    temperature_2m: Option<f64>,
    weather_code: Option<i32>,
}

// ==========================================
// 3. CUSTOM 1-BIT OLED FRAMEBUFFER
// ==========================================
struct OledBuffer {
    packet: [u8; PACKET_SIZE],
}

impl OledBuffer {
    fn new() -> Self {
        let mut packet = [0u8; PACKET_SIZE];
        packet[0] = 0x00; // Windows HID Report ID
        packet[1] = 0x61; // SteelSeries Apex OLED draw command
        Self { packet }
    }

    fn clear_pixels(&mut self) {
        self.packet[2..].fill(0);
    }

    fn as_bytes(&self) -> &[u8] {
        &self.packet
    }
}

impl OriginDimensions for OledBuffer {
    fn size(&self) -> Size {
        Size::new(OLED_WIDTH as u32, OLED_HEIGHT as u32)
    }
}

impl DrawTarget for OledBuffer {
    type Color = BinaryColor;
    type Error = core::convert::Infallible;

    fn draw_iter<I>(&mut self, pixels: I) -> Result<(), Self::Error>
    where
        I: IntoIterator<Item = Pixel<Self::Color>>,
    {
        for Pixel(coord, color) in pixels {
            if coord.x >= 0
                && coord.x < OLED_WIDTH as i32
                && coord.y >= 0
                && coord.y < OLED_HEIGHT as i32
            {
                let x = coord.x as usize;
                let y = coord.y as usize;
                // Row-major, MSB-first horizontal bit packing
                let byte_idx = 2 + (y * (OLED_WIDTH / 8)) + (x / 8);
                let bit_mask = 1 << (7 - (x % 8));

                match color {
                    BinaryColor::On => self.packet[byte_idx] |= bit_mask,
                    BinaryColor::Off => self.packet[byte_idx] &= !bit_mask,
                }
            }
        }
        Ok(())
    }
}

// ==========================================
// 4. BACKGROUND WORKERS (WEATHER & STATS)
// ==========================================
fn weather_code_to_text(code: i32) -> &'static str {
    match code {
        0 => "|| Clear",
        1..=3 => "|| Cloudy",
        45 | 48 => "|| Fog",
        51..=67 => "|| Rain",
        71..=77 => "|| Snow",
        80..=82 => "|| Showers",
        95.. => "|| Storm",
        _ => "|| Mild",
    }
}

fn fetch_vancouver_weather(client: &reqwest::blocking::Client) -> String {
    let url = format!(
        "https://api.open-meteo.com/v1/forecast/?latitude={}&longitude={}&current=temperature_2m,weather_code",
        WEATHER_LAT, WEATHER_LON
    );

    match client
        .get(&url)
        .send()
        .and_then(|r| r.json::<WeatherResponse>())
    {
        Ok(payload) => {
            if let Some(current) = payload.current {
                if let Some(temp) = current.temperature_2m {
                    let cond = current
                        .weather_code
                        .map(|c| format!(" {}", weather_code_to_text(c)))
                        .unwrap_or_default();
                    return format!("{:.1}°C{}", temp, cond);
                }
            }
            "No Data".to_string()
        }
        Err(e) => {
            eprintln!("[Weather Error] {}", e);
            "Weather Err".to_string()
        }
    }
}

fn background_worker(state: Arc<RwLock<SharedState>>, running: Arc<AtomicBool>) {
    let http_client = reqwest::blocking::Client::builder()
        .user_agent("Rust-OLED-Dashboard/1.0")
        .timeout(Duration::from_secs(8))
        .build()
        .expect("Failed to build HTTP client");

    let mut sys = System::new_with_specifics(
        RefreshKind::nothing()
            .with_cpu(CpuRefreshKind::nothing().with_cpu_usage())
            .with_memory(MemoryRefreshKind::nothing().with_ram()),
    );
    sys.refresh_cpu_usage();

    let nvml = Nvml::init().ok();
    let mut last_weather: Option<Instant> = None;

    while running.load(Ordering::Relaxed) {
        let should_fetch_weather = match last_weather {
            None => true,
            Some(t) => t.elapsed() >= Duration::from_secs(900),
        };

        if should_fetch_weather {
            let new_weather = fetch_vancouver_weather(&http_client);
            if let Ok(mut guard) = state.write() {
                guard.weather = new_weather;
            }
            last_weather = Some(Instant::now());
        }

        sys.refresh_cpu_usage();
        sys.refresh_memory();

        let cpu_pct = format!("{:.0}%", sys.global_cpu_usage());
        let ram_pct = if sys.total_memory() > 0 {
            let pct = (sys.used_memory() as f64 / sys.total_memory() as f64) * 100.0;
            format!("{:.0}%", pct)
        } else {
            "N/A".to_string()
        };

        let (gpu_pct, gpu_temp) = nvml
            .as_ref()
            .and_then(|n| n.device_by_index(0).ok())
            .map(|dev| {
                let util = dev
                    .utilization_rates()
                    .map(|u| format!("{}%", u.gpu))
                    .unwrap_or_else(|_e| "N/A".to_string());
                let temp = dev
                    .temperature(TemperatureSensor::Gpu)
                    .map(|t| format!("{}°C", t))
                    .unwrap_or_else(|_e| "N/A".to_string());
                (util, temp)
            })
            .unwrap_or_else(|| ("N/A".to_string(), "N/A".to_string()));

        if let Ok(mut guard) = state.write() {
            guard.stats_line1 = format!("CPU:{} RAM:{}", cpu_pct, ram_pct);
            guard.stats_line2 = format!("GPU:{} @ GPU:{}", gpu_pct, gpu_temp);
        }

        for _ in 0..3 {
            if !running.load(Ordering::Relaxed) {
                break;
            }
            thread::sleep(Duration::from_secs(1));
        }
    }
}

// ==========================================
// 5. HID DEVICE & RENDERING
// ==========================================
fn open_steelseries_oled(api: &HidApi) -> Result<HidDevice, String> {
    let devices: Vec<_> = api
        .device_list()
        .filter(|d| d.vendor_id() == STEELSERIES_VID && d.product_id() == DEVICE_PID)
        .collect();

    if devices.is_empty() {
        return Err(format!(
            "Device not found (VID={:#06x}, PID={:#06x})",
            STEELSERIES_VID, DEVICE_PID
        ));
    }

    let target = devices
        .iter()
        .find(|d| d.interface_number() == TARGET_INTERFACE && d.usage_page() >= 0xFF00)
        .or_else(|| {
            devices
                .iter()
                .find(|d| d.interface_number() == TARGET_INTERFACE)
        })
        .unwrap_or(&devices[0]);

    target
        .open_device(api)
        .map_err(|e| format!("Failed to open path {:?}: {}", target.path(), e))
}

fn render_and_send(
    dev: &HidDevice,
    buffer: &mut OledBuffer,
    line1: &str,
    line2: &str,
    style1: MonoTextStyle<'_, BinaryColor>,
    style2: MonoTextStyle<'_, BinaryColor>,
    y1: i32,
    y2: i32,
) {
    buffer.clear_pixels();
    let _ = Text::new(line1, Point::new(2, y1), style1).draw(buffer);
    let _ = Text::new(line2, Point::new(2, y2), style2).draw(buffer);
    let _ = dev.send_feature_report(buffer.as_bytes());
}

// ==========================================
// 6. MAIN LOOP
// ==========================================
fn main() {
    let running = Arc::new(AtomicBool::new(true));
    let r_flag = running.clone();

    ctrlc::set_handler(move || {
        r_flag.store(false, Ordering::SeqCst);
    })
    .expect("Error setting Ctrl-C handler");

    let api = HidApi::new().expect("Failed to initialize HIDAPI");
    let dev = match open_steelseries_oled(&api) {
        Ok(d) => d,
        Err(e) => {
            eprintln!(
                "Failed to open HID device: {}\nDetected SteelSeries HID interfaces:",
                e
            );
            for d in api
                .device_list()
                .filter(|d| d.vendor_id() == STEELSERIES_VID)
            {
                eprintln!(
                    "  PID: {:#06x} | Interface: {} | UsagePage: {:#06x} | Product: {}",
                    d.product_id(),
                    d.interface_number(),
                    d.usage_page(),
                    d.product_string().unwrap_or("Unknown")
                );
            }
            return;
        }
    };

    let state = Arc::new(RwLock::new(SharedState {
        weather: "Fetching...".to_string(),
        stats_line1: "CPU:N/A RAM:N/A".to_string(),
        stats_line2: "GPU:N/A @ GPU:N/A".to_string(),
    }));

    let worker_state = state.clone();
    let worker_running = running.clone();
    thread::spawn(move || background_worker(worker_state, worker_running));

    println!("Apex 5 OLED Dashboard running! Press Ctrl+C to exit.");

    let style_clock = MonoTextStyle::new(&FONT_8X13_BOLD, BinaryColor::On);
    let style_normal = MonoTextStyle::new(&FONT_6X13, BinaryColor::On);

    let mut buffer = OledBuffer::new();

    let mut tick_count: u64 = 0;
    while running.load(Ordering::Relaxed) {
        let loop_start = Instant::now();
        let now = Local::now();
        let screen = (tick_count / 5) % 3;
        match screen {
            0 => {
                let time_str = now.format("%H:%M:%S").to_string();
                let date_str = now.format("%a %d/%m/%Y").to_string();
                render_and_send(
                    &dev,
                    &mut buffer,
                    &time_str,
                    &date_str,
                    style_clock,
                    style_normal,
                    14,
                    32,
                );
            }
            1 => {
                let w_text = state
                    .read()
                    .map(|g| g.weather.clone())
                    .unwrap_or_else(|_e| "Err".to_string());
                render_and_send(
                    &dev,
                    &mut buffer,
                    "", //use your city here
                    &w_text,
                    style_normal,
                    style_normal,
                    14,
                    32,
                );
            }
            _ => {
                let (l1, l2) = state
                    .read()
                    .map(|g| (g.stats_line1.clone(), g.stats_line2.clone()))
                    .unwrap_or_else(|_e| ("Err".to_string(), "Err".to_string()));
                render_and_send(
                    &dev,
                    &mut buffer,
                    &l1,
                    &l2,
                    style_normal,
                    style_normal,
                    14,
                    32,
                );
            }
        }
        tick_count += 1;
        let elapsed = loop_start.elapsed();
        if elapsed < Duration::from_secs(1) {
            thread::sleep(Duration::from_secs(1) - elapsed);
        }
    }
    println!("\nClearing screen and closing HID device...");
    buffer.clear_pixels();
    let _ = dev.send_feature_report(buffer.as_bytes());
}
