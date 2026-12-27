# Compile

```bash
CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o build/oledv3 .
```
which is:
• CGO_ENABLED=1: Explicitly ensures C bindings compile cleanly (required since go-hid wraps C's hidapi library, and go-nvml uses cgo headers).
• -ldflags="-s -w": Strips the symbol table (-s) and DWARF debug info (-w), shrinking the final binary size by roughly 25–30% with zero impact on runtime speed.
• -trimpath: Removes your local filesystem paths (like /home/yourname/path/to/oledv3) from the compiled binary for cleaner stack traces and reproducible builds.

# Code changes

Make sure to change the following lines to adapt to your usecase:
```go
35.	weatherLat = "YOUR_GPS_LAT" // use your data using google maps
36.	weatherLon = "YOUR_GPS_LON" // use your data using google maps

...

	d := &dashboard{
		weatherLine1: "Weather: fetching",
93.		weatherLine2: "YOUR_CITY_INFO", // add your own city info
	}

```
