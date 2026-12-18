# hao-patcher

For owners of a 2012 13-inch MacBook Pro: run **macOS 27 (Golden Gate)** on it, installed from another Mac over an Ethernet cable or from a USB installer.

macOS 27.2.1 (26B131). Developer preview, for a test Mac only.

macOS 27 does not support Intel Macs, so the image is built in layers: Golden Gate's own System and Data, the Intel
kernel extensions, drivers and boot files macOS 26 (Tahoe) still ships, legacy hardware support from OpenCore Legacy
Patcher, a set of compatibility fixes, and [hao-runtime](https://github.com/lythka/hao-runtime), which runs Golden
Gate's ARM-only programs on the Intel CPU.

![macOS 27.2.1 on a 2012 MacBook Pro: About This Mac, Control Center and widgets](docs/images/desktop-intel.jpg)

[Gallery](docs/gallery.md) · [Buy me a coffee](https://buymeacoffee.com/lythka)

### Accelerated Metal on the Intel HD 4000

Maps draws its satellite view and 3D buildings with Apple's shader libraries, repaired so the HD 4000's legacy Metal
compiler accepts them. Weather's maps need argument buffers and ASTC textures,
which that legacy stack lacks; hao-patcher adds both to the shader compiler and the driver:

<p>
<img src="docs/images/gallery/maps-3d-buildings.jpg" alt="Maps satellite view with 3D buildings on the HD 4000" width="49%">
<img src="docs/images/gallery/weather-temperature-map.jpg" alt="Weather temperature map on the HD 4000" width="49%">
</p>

More in the [gallery](docs/gallery.md): Safari and YouTube, the wind and air-quality maps, WebGPU and SceneKit.

## Status

Developer preview. Developed and tested on a 2012 13-inch MacBook Pro (MacBookPro9,2: Ivy Bridge, Intel HD 4000); other
Intel Macs are untested. Tested with macOS 27.2.1 (26B131).

| Area | What works |
|---|---|
| Startup | Apple logo only; Setup Assistant, account creation, automatic login. The first start-up after installing stays busy for several minutes |
| Speed | The system's shared cache is rebuilt for this Mac during installation, with Swift metadata captured from use and Objective-C and Swift optimizations |
| Desktop | Menu bar, Dock, Finder, Liquid Glass, Control Center, Spotlight indexing, login window, lock screen |
| Graphics | Accelerated Metal through OpenCore Legacy Patcher's Metal, argument buffers, ASTC textures, hardware video decoding (YouTube 1080p) |
| Connectivity | Wi-Fi (joins from Setup Assistant and System Settings, remembered networks at startup), Ethernet, Bluetooth, AirDrop, AirPlay display discovery, sound on AirPlay speakers |
| Audio and input | Speakers, camera and microphone, brightness keys, keyboard backlight, built-in keyboard and trackpad; external USB keyboard and mouse |
| Power and ports | Sleep and wake (including the lid), battery level and charging, USB 3 at USB 3 speed, SD card slot |
| Apps | Safari (YouTube, WebGPU), Maps (3D globe, satellite, 3D buildings), Weather (forecasts; temperature, air-quality and wind maps), Photos, TV, Podcasts, Calendar, Preview, App Store, Chess, Books, News, Stocks, Terminal, System Settings |
| 3D | SceneKit scenes with materials, shadows and reflections; Quick Look and Preview open SceneKit scenes |
| Accounts | Apple Account sign-in in Setup Assistant |
| ARM-only programs | macOS 27's ARM-only programs run on the Intel CPU through hao-runtime |

### Will it work on my Mac?

| Mac | Status |
|---|---|
| MacBook Pro 13-inch, Mid 2012 (MacBookPro9,2) | Proven: hao is developed and tested on it |
| Any Intel machine with software graphics (the `generic` image) | Experimental in v0.0.1: not yet shown working on this release |
| The `blank` image (the macOS 27 layer alone, no drivers of any machine) | Experimental in v0.0.1: never built or started |
| Other Intel Macs and PCs (hackintoshes) | Untested: try it on a Mac you can erase, and tell us what happened |

The generic image is for virtual machines and non-Apple PCs. It is not for Mac hardware: on a Mac, use its model's image (today only the MacBook Pro, Mid 2012).
Broader preliminary support for other Intel Macs and PCs is planned for v0.0.2.

A Mac needs an Intel CPU with SSE4.2 and POPCNT (Core i, 2008 and later): Core 2 Duo Macs cannot run hao-runtime. If
you try another Mac, run `hao report` and attach the file to a
[compatibility report](https://github.com/lythka/hao-patcher/issues/new?template=compatibility.yml), whether it worked
or not.

**Releases:** [Releases](https://github.com/lythka/hao-patcher/releases) lists every version (each links its known issues); planned versions are the
[milestones](https://github.com/lythka/hao-patcher/milestones). v0.0.1 is signed by the owner:
[verify a release](docs/verify.md) or [reproduce it](docs/reproduce.md). Coming in v0.0.2: macOS 27's own Metal (Metal27) for
every app, in place of OpenCore Legacy Patcher's Metal.

## The installer

<img alt="The hao installer in a terminal: the Mac, the USB drive, the downloads, and macOS 27's layers being made" src="docs/images/installer.gif" width="800">

In testing for v0.0.1: making the USB installer as one terminal app. It asks which Mac and which drive, shows what is
downloaded and lets you pause it, and shows the layers of macOS 27 as they are made, each in the colour of its source:
Golden Gate, Tahoe, OpenCore Legacy Patcher and hao. The picture is the app on a pretend Mac with a replayed job, made
from [this tape](docs/tapes/installer.tape) with [VHS](https://github.com/charmbracelet/vhs); nothing in it touches a
drive.

## Risks

**Reduced security.** hao is a developer preview with reduced security: it is not as secure as macOS on a supported Mac. System Integrity Protection is partly off, Apple Mobile File Integrity (code-signature enforcement) is relaxed, and the sealed system volume and Secure Boot are off. Pointer authentication (PAC) is not enforced for the ARM code hao translates. Some Apple programs and programs with special permissions can still have code inserted into them, and a program's Apple signature does not show that it was not changed while running. Install it only on a Mac that holds nothing you need to protect.

Use hao-patcher only on a **dedicated test Mac** whose contents you can lose.

- Installing an image overwrites the whole target disk.
- [docs/security.md](docs/security.md) lists each security change; report a vulnerability privately ([SECURITY.md](SECURITY.md)).
- hao-runtime changes System files in place and has no uninstaller; see its
  [Read first](https://github.com/lythka/hao-runtime#read-first). Its binary translation is experimental and can
  crash programs or damage their data.
- To recover: hold Option at startup and boot another disk or Internet Recovery (Command-Option-R), reset NVRAM
  (Command-Option-P-R), then erase the disk and reinstall a supported macOS or restore a backup.

## Install

### Recommended (not yet tested on hardware): build on another Mac, install over an Ethernet cable

| You need | |
|---|---|
| A Mac to build on | Intel or Apple silicon, macOS 13 or newer; not one already running hao |
| An Ethernet cable | between the two Macs (an Ethernet adapter works) |
| The MacBook Pro | 13-inch, Mid 2012 (MacBookPro9,2), an internal disk of 110 GB or more; it is erased |

1. In Terminal on the build Mac, run one command. No clone, Xcode or Python installation is needed: the release
   supplies its own tools.

   ```sh
   curl -fsSL https://github.com/lythka/hao-patcher/releases/latest/download/hao | sh -s -- build-image
   ```

   Choose MacBookPro9,2, where the image goes, and **Yes** to install it over the cable; then enter your password
   once. `hao` downloads what the release names (each file checked against its checksum) and builds the image,
   rebuilding the shared cache for the MacBook Pro; this takes several hours.
2. When it says so, connect the cable, restart the MacBook Pro holding **N**, choose **Install macOS Golden Gate**,
   the image and the internal disk, and click Install. When the MacBook Pro shows a code, check the build Mac shows
   the same one and type `yes` there.
3. The MacBook Pro writes and checks the image, then restarts into Setup Assistant. The build Mac stops serving by
   itself.

### Or: a USB installer

| You need | |
|---|---|
| A Mac to make the installer | Intel or Apple silicon, macOS 13 or newer, about 73 GB free; not one already running hao |
| A USB drive | 64 GB or larger; it is erased |

1. In Terminal, run `curl -fsSL https://github.com/lythka/hao-patcher/releases/latest/download/hao | sh`. Choose the
   MacBook Pro and the USB drive, confirm, and enter your password once. Making the installer takes about 25 minutes
   after the downloads (about 48 GB).
2. Plug the USB drive into the MacBook Pro, hold Option while it starts, and choose **EFI Boot**. The installer opens
   automatically.
3. Choose the internal disk and confirm. Installing, including rebuilding the shared cache for this Mac, takes several
   hours; the Mac then restarts into Setup Assistant.

For a problem, run `hao report` on the installed Mac, or the same line ending in `sh -s -- report` on the build Mac,
and attach the file to an [issue](https://github.com/lythka/hao-patcher/issues/new/choose).

The line gives the newest announced release; a release still in testing runs the same way with its version in place
of `latest` (`.../releases/download/vX.Y.Z/hao`). [Requirements and steps](docs/install.md). Building on the
MacBook Pro itself, from one SSD, is in [Commands](docs/commands.md); it is not yet tested on hardware.

## Credits

Built on [OpenCore Legacy Patcher](https://github.com/dortania/OpenCore-Legacy-Patcher),
[OpenCore](https://github.com/acidanthera/OpenCorePkg),
[Lilu](https://github.com/acidanthera/Lilu),
[MacKernelSDK](https://github.com/acidanthera/MacKernelSDK),
[MetallibSupportPkg](https://github.com/dortania/MetallibSupportPkg),
[Apple's XNU sources](https://github.com/apple-oss-distributions/xnu) and
[QEMU](https://www.qemu.org/). [NOTICE.md](NOTICE.md) lists the third-party source and its licences.

This product includes software developed by Dortania and OpenCore Legacy Patcher
contributors.

## License

Original code is available under the [MIT license](LICENSE). Third-party code and
Apple components keep their own terms; see [NOTICE.md](NOTICE.md).

## For developers

[Progress](docs/progress.md) has the detailed lists and every fix. [Building an image](docs/building.md) covers the inputs, what the build does and testing in QEMU;
[architecture](docs/architecture.md) explains how the pieces fit, and [CONTRIBUTING.md](CONTRIBUTING.md) the tests
and conventions. To change a fix, follow its
[worked example](CONTRIBUTING.md#worked-example-one-recipe-change-clone-to-pull-request), which goes from a clean clone to a pull request.

| Path | Contents |
|---|---|
| `release/` | Image assembly, input rows, targets and patch sets |
| `patches/` | Installation recipes, one folder per fix ([format](patches/README.md)) |
| `src/` | Everything we compile, grouped by what it is (shims, metal, kernel, cache, recovery, installer, host-tools, vm), and its one build driver `release/build/build` ([src/README.md](src/README.md)). `src/installer/hao-tui` is the installer app and its engine in Go; it is replacing the Python command step by step |
| `tools/` | The commands people run (`hao`, `hao-contract`, `acquire`, `asset-build`, the `ssdimg` launcher) and Python helpers that are not compiled |
| `docs/` | Status, architecture, inputs and build guide |
