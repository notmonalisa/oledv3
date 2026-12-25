import datetime
import json
import platform
import signal
import subprocess
import threading
import time
import urllib.request
import hid
from PIL import Image, ImageDraw, ImageFont

# ==========================================
# 1. HARDWARE & APP CONFIGURATION
# ==========================================
STEELSERIES_VID = 0x1038
DEVICE_PID = 0x161C       # SteelSeries Apex 5
TARGET_INTERFACE = 1      # Interface 1 handles OLED commands on Apex 5
OLED_WIDTH, OLED_HEIGHT = 128, 40

WEATHER_LAT = "" # use your data using google maps
WEATHER_LON = "" # use your data using google maps

# ==========================================
# 2. THREAD-SAFE SHARED STATE
# ==========================================
state_lock = threading.RLock()
weather_str = "Fetching..."
stats_lines = ("CPU:N/A GPU:N/A", "RAM:N/A GPU:N/A")
running = True

# ==========================================
# 3. BACKGROUND WORKERS (WEATHER & STATS)
# ==========================================
def weather_code_to_text(code: int) -> str:
    if code == 0: return "Clear"
    if 1 <= code <= 3: return "Cloudy"
    if code in (45, 48): return "Fog"
    if 51 <= code <= 67: return "Rain"
    if 71 <= code <= 77: return "Snow"
    if 80 <= code <= 82: return "Showers"
    if code >= 95: return "Storm"
    return "Mild"

def fetch_vancouver_weather():
    global weather_str
    url = (
        f"https://api.open-meteo.com"
        f"/v1/forecast/"
        f"?latitude={WEATHER_LAT}&longitude={WEATHER_LON}"
        f"&current=temperature_2m,weather_code"
    )
    try:
        req = urllib.request.Request(url, headers={"User-Agent": "Python-OLED-Dashboard/1.0"})
        with urllib.request.urlopen(req, timeout=8) as resp:
            payload = json.loads(resp.read().decode("utf-8"))
            current = payload.get("current", {})
            temp = current.get("temperature_2m")
            code = current.get("weather_code")

            if temp is not None:
                condition = f" {weather_code_to_text(int(code))}" if code is not None else ""
                formatted = f"{temp:.1f}°C{condition}"
            else:
                formatted = "No Data"
    except Exception as e:
        print(f"[Weather Error] {type(e).__name__}: {e}")
        formatted = "Weather Err"

    with state_lock:
        weather_str = formatted

# powershell way is how I started, won't be the same in future

def poll_system_stats() -> tuple[str, str]:
    cpu_pct, ram_pct = "N/A", "N/A"
    gpu_pct, gpu_temp = "N/A", "N/A"
    sys_os = platform.system()

    if sys_os == "Windows":
        ps_cmd = (
            "$c=(Get-CimInstance Win32_Processor | Measure-Object -Property LoadPercentage -Average).Average; "
            "$o=Get-CimInstance Win32_OperatingSystem; "
            "$r=[math]::Round((($o.TotalVisibleMemorySize-$o.FreePhysicalMemory)/$o.TotalVisibleMemorySize)*100); "
            'Write-Output "$([math]::Round($c))%|$r%"'
        )
        try:
            out = subprocess.check_output(
                ["powershell", "-NoProfile", "-Command", ps_cmd],
                timeout=3,
                stderr=subprocess.DEVNULL,
                creationflags=0x08000000  # CREATE_NO_WINDOW
            ).decode().strip()
            parts = out.split("|")
            if len(parts) == 2:
                cpu_pct, ram_pct = parts[0], parts[1]
        except Exception:
            pass

    elif sys_os == "Darwin":
        try:
            out = subprocess.check_output(
                ["sh", "-c", 'top -l 1 | grep "CPU usage" | awk \'{print $3}\''],
                timeout=3,
                stderr=subprocess.DEVNULL
            ).decode().strip()
            if out:
                cpu_pct = out
        except Exception:
            pass

    elif sys_os == "Linux":
        try:
            with open("/proc/meminfo") as f:
                mem = {l.split(":")[0]: int(l.split()[1]) for l in f if ":" in l}
                ram_pct = f"{round(((mem['MemTotal'] - mem['MemAvailable']) / mem['MemTotal']) * 100)}%"
            with open("/proc/loadavg") as f:
                cpu_pct = f"{f.read().split()[0]}"
        except Exception:
            pass

    # NVIDIA GPU % and Temp (°C)
    try:
        out = subprocess.check_output(
            ["nvidia-smi", "--query-gpu=utilization.gpu,temperature.gpu", "--format=csv,noheader,nounits"],
            timeout=2,
            stderr=subprocess.DEVNULL,
            creationflags=0x08000000 if sys_os == "Windows" else 0
        ).decode().strip()
        parts = out.split(",")
        if len(parts) == 2 and parts[0].strip().isdigit():
            gpu_pct = f"{parts[0].strip()}%"
            gpu_temp = f"{parts[1].strip()}°C"
    except Exception:
        pass

    return f"CPU:{cpu_pct} GPU:{gpu_pct}", f"RAM:{ram_pct} GPU:{gpu_temp}"

def background_worker():
    global stats_lines
    last_weather = 0.0
    while running:
        now = time.monotonic()
        if now - last_weather >= 900:  # Every 15 minutes
            fetch_vancouver_weather()
            last_weather = now

        new_stats = poll_system_stats()
        with state_lock:
            stats_lines = new_stats

        for _ in range(3):
            if not running:
                break
            time.sleep(1)

# ==========================================
# 4. FAST C-LEVEL PIL RENDERER & HID SENDER
# ==========================================
def load_crisp_font(size: int):
    for font_name in ("consola.ttf", "arial.ttf", "DejaVuSansMono.ttf"):
        try:
            return ImageFont.truetype(font_name, size)
        except Exception:
            continue
    return ImageFont.load_default(size=size)

FONT_CLOCK = load_crisp_font(17)
FONT_DATE  = load_crisp_font(13)
FONT_STATS = load_crisp_font(12)

CANVAS = Image.new("1", (OLED_WIDTH, OLED_HEIGHT), 0)
DRAW = ImageDraw.Draw(CANVAS)
HID_PACKET = bytearray(2 + (OLED_WIDTH * OLED_HEIGHT // 8))
HID_PACKET[0] = 0x00  # Windows HID Report ID
HID_PACKET[1] = 0x61  # SteelSeries Apex OLED draw command

def render_and_send(dev, line1: str, line2: str, font1=FONT_STATS, font2=FONT_STATS, y1=4, y2=22):
    DRAW.rectangle((0, 0, OLED_WIDTH, OLED_HEIGHT), fill=0)
    DRAW.text((2, y1), line1, fill=1, font=font1)
    DRAW.text((2, y2), line2, fill=1, font=font2)

    # Row-major, MSB-first horizontal packing (640 bytes)
    HID_PACKET[2:] = CANVAS.tobytes("raw", "1")
    dev.send_feature_report(HID_PACKET)

def open_steelseries_oled():
    devices = hid.enumerate(STEELSERIES_VID, DEVICE_PID)
    if not devices:
        raise RuntimeError(f"Device not found (VID={hex(STEELSERIES_VID)}, PID={hex(DEVICE_PID)})")

    target = next(
        (d["path"] for d in devices if d.get("interface_number") == TARGET_INTERFACE and d.get("usage_page", 0) >= 0xFF00),
        next((d["path"] for d in devices if d.get("interface_number") == TARGET_INTERFACE), devices[0]["path"])
    )
    dev = hid.device()
    dev.open_path(target)
    return dev

# ==========================================
# 5. MAIN LOOP
# ==========================================
def handle_exit(signum, frame):
    global running
    running = False

def main():
    signal.signal(signal.SIGINT, handle_exit)
    signal.signal(signal.SIGTERM, handle_exit)

    try:
        dev = open_steelseries_oled()
    except Exception as e:
        print(f"Failed to open HID device: {e}\nDetected SteelSeries HID interfaces:")
        for d in hid.enumerate(STEELSERIES_VID):
            print(f"  PID: {hex(d['product_id'])} | Interface: {d['interface_number']} | UsagePage: {hex(d.get('usage_page', 0))} | Product: {d['product_string']}")
        return

    threading.Thread(target=background_worker, daemon=True).start()
    print("Apex 5 OLED Dashboard running! Press Ctrl+C to exit.")
    tick_count = 0

    try:
        while running:
            loop_start = time.monotonic()
            now = datetime.datetime.now()
            screen = (tick_count // 5) % 3

            if screen == 0:
                render_and_send(
                    dev,
                    now.strftime("%H:%M:%S"),
                    now.strftime("%a, %d/%m/%Y"),
                    font1=FONT_CLOCK,
                    font2=FONT_DATE,
                    y1=2,
                    y2=22
                )
            elif screen == 1:
                with state_lock:
                    w_text = weather_str
                render_and_send(dev, "", w_text) # your city here
            else:
                with state_lock:
                    l1, l2 = stats_lines
                render_and_send(dev, l1, l2)

            tick_count += 1

            elapsed = time.monotonic() - loop_start
            if elapsed < 1.0:
                time.sleep(1.0 - elapsed)
    finally:
        print("\nClearing screen and closing HID device...")
        try:
            HID_PACKET[2:] = bytes(OLED_WIDTH * (OLED_HEIGHT // 8))
            dev.send_feature_report(HID_PACKET)
            dev.close()
        except Exception:
            pass

if __name__ == "__main__":
    main()
