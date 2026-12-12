---
name: android-device
description: Run, test and show an Android app on your own Android emulator: start it with switchboard_device_start, then adb from your shell (install, instrumentation tests, logcat, input, screenshots, screen recordings, reaching your dev server), and stop it when done
arguments: optional what to run, e.g. "the app's instrumentation tests"
---

# Your Android device

Your chat has its own Android emulator (Google APIs system image, x86_64), running beside your
container on the same machine. You don't run the emulator yourself: start it with the tool, then
use plain `adb` from your shell.

## 1. Start it

Call `switchboard_device_start` (no arguments: the project's Android version and shape). It
answers once the device has booted, with its serial `emulator-5554`, size and density. A first
start on a machine downloads Android and sets a base device up once (minutes): when it answers
"preparing", call it again, it waits for it. A start from a stopped device takes about 20 s.

```sh
adb devices                       # emulator-5554  device
adb shell getprop ro.build.version.sdk
```

There is no `adb connect` to do, and no `emulator` command: the device is already there.
`adb emu …` (the emulator's console) isn't offered.

## 2. Build, install, test

Build with the project's own tools (Gradle, Flutter, React Native…): your container needs their
SDK; the device only runs what you install.

```sh
adb install -r -t app/build/outputs/apk/debug/app-debug.apk
adb shell am start -W -n com.example/.MainActivity
./gradlew connectedDebugAndroidTest          # finds emulator-5554 itself
adb shell am instrument -w com.example.test/androidx.test.runner.AndroidJUnitRunner
```

- Logs: `adb logcat -d -t 500 '*:W'` (a crash: `adb logcat -d -b crash`). Clear first with
  `adb logcat -c` so you read only this run's.
- Input: `adb shell input tap X Y`, `input text 'hello'`, `input keyevent KEYCODE_BACK`,
  `input swipe X1 Y1 X2 Y2 300`. The screen's size is in the start's answer.
- What is on screen: `adb exec-out uiautomator dump /dev/tty` (the views, their text and bounds:
  find what to tap there, not by guessing pixels).

## 3. Your dev server, from the device

The device reaches the internet only as your chat does (its network policy). To reach a server
running in your container, reverse a port over adb:

```sh
adb reverse tcp:8080 tcp:8080     # the device's localhost:8080 is your container's
```

## 4. Show it

- Screenshot: `adb exec-out screencap -p > shot.png`, look at it, then `switchboard_attach` it.
- Video: `adb shell screenrecord --time-limit 30 /sdcard/flow.mp4 &` while you drive it, then
  `adb pull /sdcard/flow.mp4` and attach it (the record-flows skill: what makes a good one).
- The user can watch the device's screen live from the chat's resources (view only).

## 5. Keep it tidy

- `switchboard_device_status`: its state, what stops it, the versions ready on this machine.
- `switchboard_device_stop` when you are done: it frees the machine's memory. Its apps and data
  are kept for the next start; `wipe: true` frees them too, `fresh: true` on a start begins
  from a clean device.
- It stops by itself after 20 minutes without adb use, and with your chat. If it ran out of
  memory, the next start says so: test with fewer apps open, or stop and start it.
