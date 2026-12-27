# Steps to apply UDEV rules
This is optional such that the binary doesn't need `root` permission to run ;))

1. Create the udev rule file

Run this command in your terminal:
```bash
echo 'KERNEL=="hidraw*", ATTRS{idVendor}=="1038", ATTRS{idProduct}=="161c", MODE="0660", GROUP="plugdev", TAG+="uaccess"' | sudo tee /etc/udev/rules.d/99-steelseries-apex5.rules
```
Why this rule works reliably across any port:
• KERNEL=="hidraw*" targets every hidraw node created for the keyboard (hidraw1 through hidraw5, or whatever numbers they get next boot).
• ATTRS{idVendor}=="1038", ATTRS{idProduct}=="161c" climbs up from the hidraw interface to the parent USB device descriptor, so it works on any USB bus or port.
• TAG+="uaccess" automatically grants read/write access to your currently logged-in desktop user via systemd-logind (the modern standard on Ubuntu, Fedora, Arch, etc.).
• MODE="0660", GROUP="plugdev" acts as a fallback if your distro doesn't use uaccess (make sure your user is in plugdev, or change 0660 to 0666 if you want any local process to access it).



2. Reload udev and apply immediately

Run these two commands so you don't even have to unplug your keyboard:
```bash
sudo udevadm control --reload-rules
sudo udevadm trigger --subsystem-match=hidraw
```


3. Verify and run

Check that /dev/hidraw2 and /dev/hidraw5 now show + (ACL permissions) or updated group ownership:
```bash
ls -l /dev/hidraw2 /dev/hidraw5
```

Then run your Go app again to test:
```bash
go run .
```

