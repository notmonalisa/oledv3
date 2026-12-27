use anyhow::{anyhow, bail, Context, Result};
use chrono::Local;
use font8x8::{UnicodeFonts, BASIC_FONTS};
use hidapi::{HidApi, HidDevice};
use image::{GrayImage, Luma};
use nvml_wrapper::{enum_wrappers::device::TemperatureSensor, Nvml};
use serde::Deserialize;
use std::{
    sync::{
        atomic::{AtomicBool, Ordering},
        mpsc::{self, Receiver, RecvTimeoutError, Sender},
        Arc,
    },
    thread::{self, JoinHandle},
    time::{Duration, Instant},
};
use sysinfo::{CpuRefreshKind, MemoryRefreshKind, RefreshKind, System};

const VENDOR_ID: u16 = 0x1038;
const PRODUCT_ID: u16 = 0x161c;

const WIDTH: u32 = 128;
const HEIGHT: u32 = 40;

const REPORT_SIZE: usize = 643;
const COMMAND_ID: u8 = 0x61;

const LATITUDE: &str = "YOUR_GPS_LAT"; // use your data from google maps
const LONGITUDE: &str = "YOUR_GPS_LON"; // use your data from google maps

const STATS_INTERVAL: Duration = Duration::from_secs(3);
const WEATHER_INTERVAL: Duration = Duration::from_secs(15 * 60);
const SHUTDOWN_POLL_INTERVAL: Duration = Duration::from_millis(100);

#[derive(Clone, Debug)]
struct Dashboard {
    cpu_percent: f32,
    ram_percent: f32,
    gpu: Option<(u32, u32)>, // utilization %, temperature °C
    gpu_status: String,
    weather_line1: String,
    weather_line2: String,
}

impl Default for Dashboard {
    fn default() -> Self {
        Self {
            cpu_percent: 0.0,
            ram_percent: 0.0,
            gpu: None,
            gpu_status: "GPU: waiting".to_owned(),
            weather_line1: "Weather: fetching".to_owned(),
            weather_line2: "YOUR_CITY_HERE".to_owned(), // use your city name
        }
    }
}

enum Update {
    Stats {
        cpu_percent: f32,
        ram_percent: f32,
        gpu: Option<(u32, u32)>,
        gpu_status: String,
    },
    Weather {
        line1: String,
        line2: String,
    },
}

#[derive(Deserialize)]
struct WeatherResponse {
    current: CurrentWeather,
}

#[derive(Deserialize)]
struct CurrentWeather {
    temperature_2m: f64,
    relative_humidity_2m: f64,
    weather_code: i32,
}

fn main() -> Result<()> {
    let running = Arc::new(AtomicBool::new(true));
    let signal_flag = Arc::clone(&running);

    ctrlc::set_handler(move || {
        signal_flag.store(false, Ordering::SeqCst);
    })
    .context("install Ctrl+C handler")?;

    let api = HidApi::new().context("initialize HIDAPI")?;
    let device = open_oled(&api).context("open Apex 5 OLED interface")?;

    let (tx, rx) = mpsc::channel();

    let stats_thread = spawn_stats_worker(tx.clone(), Arc::clone(&running));
    let weather_thread = spawn_weather_worker(tx, Arc::clone(&running));

    run_display_loop(&device, rx, &running)?;

    // Ask workers to stop before joining them. Their waits are interruptible
    // through the shared flag, so shutdown doesn't have to wait 15 minutes.
    running.store(false, Ordering::SeqCst);

    join_worker(stats_thread, "stats");
    join_worker(weather_thread, "weather");

    if let Err(error) = send_frame(&device, &GrayImage::new(WIDTH, HEIGHT)) {
        eprintln!("blank OLED on exit: {error:#}");
    }

    Ok(())
}

fn open_oled(api: &HidApi) -> Result<HidDevice> {
    let mut candidates: Vec<_> = api
        .device_list()
        .filter(|info| {
            info.vendor_id() == VENDOR_ID
                && info.product_id() == PRODUCT_ID
                && info.usage_page() >= 0xff00
        })
        .collect();

    candidates.sort_by_key(|info| {
        !(info.usage_page() == 0xffc0 && info.usage() == 0x1)
    });

    for info in candidates {
        match info.open_device(api) {
            Ok(device) => return Ok(device),
            Err(error) => {
                eprintln!(
                    "could not open HID interface (usage page {:#x}, usage {:#x}): {error}",
                    info.usage_page(),
                    info.usage()
                );
            }
        }
    }

    bail!("no openable vendor-defined Apex 5 HID interface found")
}

fn spawn_stats_worker(
    tx: Sender<Update>,
    running: Arc<AtomicBool>,
) -> JoinHandle<()> {
    thread::spawn(move || {
        let mut system = System::new_with_specifics(
            RefreshKind::new()
                .with_cpu(CpuRefreshKind::everything())
                .with_memory(MemoryRefreshKind::everything()),
        );

        let nvml = match Nvml::init() {
            Ok(nvml) => Some(nvml),
            Err(error) => {
                eprintln!("initialize NVML: {error}");
                None
            }
        };

        while running.load(Ordering::SeqCst) {
            system.refresh_cpu();
            system.refresh_memory();

            let cpu_percent = system.global_cpu_info().cpu_usage();
            let ram_percent = if system.total_memory() > 0 {
                system.used_memory() as f32 * 100.0 / system.total_memory() as f32
            } else {
                0.0
            };

            let (gpu, gpu_status) = read_gpu(nvml.as_ref());

            if tx
                .send(Update::Stats {
                    cpu_percent,
                    ram_percent,
                    gpu,
                    gpu_status,
                })
                .is_err()
            {
                break;
            }

            if !interruptible_wait(&running, STATS_INTERVAL) {
                break;
            }
        }
    })
}

fn read_gpu(nvml: Option<&Nvml>) -> (Option<(u32, u32)>, String) {
    let Some(nvml) = nvml else {
        return (None, "NVML unavailable".to_owned());
    };

    let device = match nvml.device_by_index(0) {
        Ok(device) => device,
        Err(error) => {
            eprintln!("get NVIDIA GPU: {error}");
            return (None, "NVIDIA GPU unavailable".to_owned());
        }
    };

    let utilization = match device.utilization_rates() {
        Ok(value) => value.gpu,
        Err(error) => {
            eprintln!("read GPU utilization: {error}");
            return (None, "GPU stats unavailable".to_owned());
        }
    };

    let temperature = match device.temperature(TemperatureSensor::Gpu) {
        Ok(value) => value,
        Err(error) => {
            eprintln!("read GPU temperature: {error}");
            return (None, "GPU stats unavailable".to_owned());
        }
    };

    (Some((utilization, temperature)), String::new())
}

fn spawn_weather_worker(
    tx: Sender<Update>,
    running: Arc<AtomicBool>,
) -> JoinHandle<()> {
    thread::spawn(move || {
        let client = match reqwest::blocking::Client::builder()
            .timeout(Duration::from_secs(10))
            .build()
        {
            Ok(client) => client,
            Err(error) => {
                eprintln!("build weather HTTP client: {error}");
                return;
            }
        };

        while running.load(Ordering::SeqCst) {
            let (line1, line2) = match fetch_weather(&client) {
                Ok(weather) => weather,
                Err(error) => {
                    eprintln!("fetch weather: {error:#}");
                    ("Weather: fetch failed".to_owned(), String::new())
                }
            };

            if tx.send(Update::Weather { line1, line2 }).is_err() {
                break;
            }

            if !interruptible_wait(&running, WEATHER_INTERVAL) {
                break;
            }
        }
    })
}

fn fetch_weather(client: &reqwest::blocking::Client) -> Result<(String, String)> {
    let url = format!(
        "https://api.open-meteo.com/v1/forecast\
         ?latitude={LATITUDE}\
         &longitude={LONGITUDE}\
         &current=temperature_2m,relative_humidity_2m,weather_code\
         &temperature_unit=celsius"
    );

    let response: WeatherResponse = client
        .get(url)
        .send()
        .context("send weather request")?
        .error_for_status()
        .context("weather API returned an error status")?
        .json()
        .context("decode weather response")?;

    Ok((
        format!(
            "{:.1}C {}",
            response.current.temperature_2m,
            weather_description(response.current.weather_code)
        ),
        format!("Humidity {:.0}%", response.current.relative_humidity_2m),
    ))
}

fn run_display_loop(
    device: &HidDevice,
    rx: Receiver<Update>,
    running: &AtomicBool,
) -> Result<()> {
    let started = Instant::now();
    let mut dashboard = Dashboard::default();
    let mut next_frame = Instant::now();

    while running.load(Ordering::SeqCst) {
        // Receive worker updates without blocking the display refresh loop.
        loop {
            match rx.try_recv() {
                Ok(Update::Stats {
                    cpu_percent,
                    ram_percent,
                    gpu,
                    gpu_status,
                }) => {
                    dashboard.cpu_percent = cpu_percent;
                    dashboard.ram_percent = ram_percent;
                    dashboard.gpu = gpu;
                    dashboard.gpu_status = gpu_status;
                }
                Ok(Update::Weather { line1, line2 }) => {
                    dashboard.weather_line1 = line1;
                    dashboard.weather_line2 = line2;
                }
                Err(mpsc::TryRecvError::Empty) => break,
                Err(mpsc::TryRecvError::Disconnected) => {
                    running.store(false, Ordering::SeqCst);
                    break;
                }
            }
        }

        if !running.load(Ordering::SeqCst) {
            break;
        }

        if Instant::now() >= next_frame {
            let screen = (started.elapsed().as_secs() / 5 % 3) as usize;
            let clock = Local::now();
            let frame = draw_screen(&dashboard, screen, clock);

            if let Err(error) = send_frame(device, &frame) {
                eprintln!("OLED update failed: {error:#}");
            }

            next_frame = Instant::now() + Duration::from_secs(1);
        }

        // Briefly wait for a worker update; cap the wait so Ctrl+C remains
        // responsive even when no updates arrive.
        match rx.recv_timeout(SHUTDOWN_POLL_INTERVAL) {
            Ok(update) => apply_update(&mut dashboard, update),
            Err(RecvTimeoutError::Timeout) => {}
            Err(RecvTimeoutError::Disconnected) => {
                running.store(false, Ordering::SeqCst);
            }
        }
    }

    Ok(())
}

fn apply_update(dashboard: &mut Dashboard, update: Update) {
    match update {
        Update::Stats {
            cpu_percent,
            ram_percent,
            gpu,
            gpu_status,
        } => {
            dashboard.cpu_percent = cpu_percent;
            dashboard.ram_percent = ram_percent;
            dashboard.gpu = gpu;
            dashboard.gpu_status = gpu_status;
        }
        Update::Weather { line1, line2 } => {
            dashboard.weather_line1 = line1;
            dashboard.weather_line2 = line2;
        }
    }
}

fn draw_screen(dashboard: &Dashboard, screen: usize, now: chrono::DateTime<Local>) -> GrayImage {
    let mut image = GrayImage::new(WIDTH, HEIGHT);

    match screen {
        0 => {
            draw_text(&mut image, 2, 2, &now.format("%H:%M:%S").to_string());
            draw_text(&mut image, 2, 22, &now.format("%a | %m/%d/%Y").to_string());
        }
        1 => {
            draw_text(&mut image, 2, 1, "Vancouver, BC");
            draw_text(&mut image, 2, 14, &fit_text(&dashboard.weather_line1, 19));
            draw_text(&mut image, 2, 26, &fit_text(&dashboard.weather_line2, 19));
        }
        _ => {
            draw_text(
                &mut image,
                2,
                2,
                &format!(
                    "CPU:{:.0}% RAM:{:.0}%",
                    dashboard.cpu_percent, dashboard.ram_percent
                ),
            );

            let gpu_line = match dashboard.gpu {
                Some((usage, temperature)) => {
                    format!("GPU:{usage}% @ {temperature}C")
                }
                None => dashboard.gpu_status.clone(),
            };

            draw_text(&mut image, 2, 20, &fit_text(&gpu_line, 19));
        }
    }

    image
}

fn draw_text(image: &mut GrayImage, x: u32, y: u32, text: &str) {
    for (char_index, character) in text.chars().enumerate() {
        let Some(glyph) = BASIC_FONTS.get(character) else {
            continue;
        };

        for (glyph_y, row) in glyph.iter().enumerate() {
            for glyph_x in 0..8 {
                if row & (1 << glyph_x) == 0 {
                    continue;
                }

                let pixel_x = x + char_index as u32 * 8 + glyph_x;
                let pixel_y = y + glyph_y as u32;

                if pixel_x < WIDTH && pixel_y < HEIGHT {
                    image.put_pixel(pixel_x, pixel_y, Luma([255]));
                }
            }
        }
    }
}

fn fit_text(text: &str, max_chars: usize) -> String {
    text.chars().take(max_chars).collect()
}

fn send_frame(device: &HidDevice, image: &GrayImage) -> Result<()> {
    let mut report = vec![0u8; REPORT_SIZE];
    report[0] = 0x00; // HID report ID
    report[1] = COMMAND_ID;

    for y in 0..HEIGHT {
        for x in 0..WIDTH {
            if image.get_pixel(x, y)[0] == 0 {
                continue;
            }

            let bit_index = (y * WIDTH + x) as usize;
            report[2 + bit_index / 8] |= 1 << (7 - bit_index % 8);
        }
    }

    device
        .send_feature_report(&report)
        .map_err(|error| anyhow!("send OLED feature report: {error}"))?;

    Ok(())
}

fn interruptible_wait(running: &AtomicBool, duration: Duration) -> bool {
    let deadline = Instant::now() + duration;

    while running.load(Ordering::SeqCst) {
        let now = Instant::now();
        if now >= deadline {
            return true;
        }

        thread::sleep(
            (deadline - now).min(SHUTDOWN_POLL_INTERVAL),
        );
    }

    false
}

fn join_worker(handle: JoinHandle<()>, name: &str) {
    if handle.join().is_err() {
        eprintln!("{name} worker panicked");
    }
}

fn weather_description(code: i32) -> &'static str {
    match code {
        0 => "Clear",
        1..=3 => "Cloudy",
        45 | 48 => "Fog",
        51..=67 => "Rain",
        71..=77 => "Snow",
        80..=82 => "Showers",
        95..=i32::MAX => "Storm",
        _ => "Weather",
    }
}
