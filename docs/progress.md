# Status and progress

What works on the development Mac (MacBookPro9,2: Ivy Bridge, Intel HD 4000), what doesn't yet, and what changed.
Back to the [README](../README.md).

Tested with macOS 27.2.1 (26B131) on the MacBookPro9,2, 2026-11-14 to 2026-11-15.
[The 26B131 repair review](repair-review-26B131.md) records earlier evidence.

**Working**
- Startup: an Apple logo only; the screen comes on about 46 s after the kernel starts (about 50 s on the first start-up); Setup
  Assistant from Language to account creation, and the automatic login after it.
- Desktop: menu bar, Dock, Finder, Liquid Glass, Control Center, login window and lock screen. Finder stays up
  through sidebar navigation, views, Quick Look and Get Info; Spotlight indexing keeps running.
- Graphics: accelerated Metal on the HD 4000, including argument buffers and ASTC textures; hardware video decoding
  (YouTube 1080p H.264, no dropped frames).
- Connectivity: Wi-Fi joins from Setup Assistant and System Settings, and remembered networks at startup; Ethernet connects; Bluetooth pairs devices; AirDrop finds nearby devices; AirPlay
  displays are discovered, and sound plays on AirPlay speakers.
- Audio and input: the built-in speakers, camera and microphone, brightness keys, keyboard backlight, keyboard and
  trackpad; an external USB keyboard and mouse.
- Power and ports: sleep and wake, including the lid; battery level and charging; USB 3 ports at USB 3 speed; the SD
  card slot.
- Safari: web pages, YouTube, WebGPU compute and rendering.
- Maps: the satellite 3D globe, street-level satellite and 3D buildings.
- Weather: conditions, hourly and 10-day forecasts; the temperature, air-quality, wind and precipitation maps; the
  animated sky with its cloud layers by day and night, stars, rain, lightning and snow.
- SceneKit: 3D scenes with physically based materials, shadows and reflections; Quick Look and Preview open them.
- Photos opens and shows the library; Music, TV and Podcasts play.
- Calendar, Preview, App Store, Books, News, Stocks, Terminal and System Settings open and stay running.
- macOS 27's ARM-only programs run on the Intel CPU through hao-runtime.
- iMessage; App Store sign-in and installs, including apps built only for Apple silicon, which run on the Intel CPU
  through hao-runtime.

**In development**
- Weather: the lightning bolt is drawn without its glow; with the sidebar's city cards shown the sky runs at about
  22 frames per second instead of 30.
- Spotlight: local app results. The next image lets macOS download its search data (only dyld is treated as
  an internal install, so the asset service uses Apple's public servers).
- Live Text: the analysis service runs text recognition on the HD 4000; results in Photos
  and Preview are being finished.
- Maps pin shadows: the VectorKit shader repair is built and installed.
- Performance of translated code: general code runs at about 1/2 to 1/3 of native speed;
  vector and floating-point work is profiled, with hao-runtime optimizations lined up.
- Safari WebGL and canvases: WebGPU computes and renders correctly; WebGL drawing and showing WebGL and WebGPU
  canvases on screen are being worked on.
- Freeform: opens; opening a board is being fixed in hao-runtime.
- Maps links to a coordinate (`maps://?ll=`): fixed in hao-runtime, in the next payload.
- RealityKit: needs placement heaps, which the HD 4000's Metal driver lacks.
- Software updates, external displays, the headphone jack and Thunderbolt: not tested yet.

## What's new

- **2026-12-13:** in the next image: Weather's sky draws its clouds, stars, rain and snow on the HD 4000 (the
  Metal compiler wrapper names argument-buffer samplers in render programs, `golden-gate-metal-argbuf`); ASTC
  textures load and read back; Swift's awaits on Metal command buffers return (`metalold-selectors`); the shader
  libraries of Catalyst apps (VFX, WeatherUI, ARKit, AvatarKit, Portrait and five more) are repaired for the
  HD 4000 compiler (`golden-gate-metal-libraries`).
- **2026-11-15:** in the next image: Swift's prespecialized metadata stays on in the Intel shared cache
  (`golden-gate-userspace` r75-r78); macOS 27's model lists no longer switch off Sidecar, AirPlay to Mac and
  Continuity Camera on this Mac (r77); App Store apps are checked for missing Intel code after each install or
  update (`golden-gate-appstore-slices`).
- **2026-11-14:** in the next image: Photos' zoom to the full-size view reads the HD 4000's image planes with
  their own row pitch (`golden-gate-hd4000-planes`); Weather's precipitation map no longer aborts and Safari's
  WebGPU uniforms compile (`golden-gate-metal-argbuf` r4, r5); hao-runtime keeps Finder and Spotlight's indexer
  up and makes Control Center's first open after a restart faster. The USB installer uses only the Recovery's
  own commands, keeps the Mac awake, and can resume a failed install.
- **Weather and WebGPU in the image:** the Metal argument-buffer support now installs with the image
  (`golden-gate-metal-argbuf`).
- **Faster first login:** new accounts start from a preloaded account template (app and widget containers,
  widget descriptors, Reminders stores), so the first login doesn't build them.
- **Only dyld is treated as an internal install:** the `ic_csr_internal` boot argument is gone, so the rest of
  macOS behaves as on a customer Mac and can download its Spotlight, Siri and language assets.
- **mDNSResponder:** no longer crashes when AirDrop registers its service (Wi-Fi peer-to-peer compatibility).
- **Background services:** the Kerberos daemon (`gssd`) crash loop is fixed (hao-runtime 397b267).
- **Clean startup:** an Apple logo only, with the OpenCore RELEASE build; developer access and diagnostics are a
  separate opt-in pack.
- **`hao` command:** hardware detection, downloads, verification and image builds from one command
  ([tools/hao](../tools/hao)).
- **Earlier (2026-11-11 to 11-12):** native Metal argument buffers and ASTC textures on the HD 4000; SceneKit's
  shader library repaired; Wi-Fi joining from Setup and automatic joining; Setup's automatic login; Spotlight and
  the `rapportd` and Control Center crash loops fixed; preloaded shader, icon and font caches; recipes run once in
  set-file order.

In development: Control Center and widgets, Live Text, Spotlight's local results, Maps shadows,
faster translated vector and floating-point code.

## Fixes

Each fix has an installation recipe in `patches/` and its source in `src/` (built by `src/build`, or by the
folder's own tool when it starts from Apple's files); a few Python helpers that are not compiled are in `tools/`.

| Fix | Recipe | Source |
|---|---|---|
| Intel kernel, boot and platform repairs | `darwin27-kernel`, `hao-opencore` | [src/kernel/fixes](../src/kernel/fixes), [src/kernel/foundation](../src/kernel/foundation) |
| Metal libraries and framebuffer | `golden-gate-metal-libraries`, `golden-gate-metal-framebuffer` | [tools/metal-fixes](../tools/metal-fixes), [src/cache/metallib](../src/cache/metallib) |
| First-boot hello and Welcome animation | `golden-gate-hello` | [patches/golden-gate-hello](../patches/golden-gate-hello), [src/cache/metallib](../src/cache/metallib) |
| Legacy Metal selectors | `metalold-selectors` | [src/shims/metalold-selectors](../src/shims/metalold-selectors) |
| CoreSpotlight API adapter | `golden-gate-corespotlight-compat` | [src/shims/corespotlight](../src/shims/corespotlight) |
| Control Center transitions that a late step overwrote (details after a click away, no closing fade) | `golden-gate-control-center-guards`, `golden-gate-native-identities` | [patches/golden-gate-control-center-guards](../patches/golden-gate-control-center-guards) |
| Display and WindowServer adapters | `golden-gate-windowserver-filter` | [tools/display-fixes](../tools/display-fixes), [src/shims/display-state](../src/shims/display-state) |
| Userspace and pre-login audio adapters | `golden-gate-userspace` | [patches/golden-gate-userspace](../patches/golden-gate-userspace), [tools/audiomxd-fix](../tools/audiomxd-fix) |
| Wi-Fi and Wi-Fi peer-to-peer adapters | `golden-gate-wifi-compat` | [patches/golden-gate-wifi-compat](../patches/golden-gate-wifi-compat) |
| OCLP's drivers and libraries: Metal, HD 4000, Broadcom Wi-Fi, built-in sound | `oclp-metal-3802`, `oclp-intel-hd4000`, `oclp-wireless-modern`, `oclp-audio-modern` | [src/host-tools/oclp-hardware](../src/host-tools/oclp-hardware) |
| The EFI partition and OpenCore for each target | `opencore-mbp92`, `opencore-generic`, `hao-opencore`; `opencore-user` for a machine's own OpenCore | [release/stages/build-efi.py](../release/stages/build-efi.py) |
| Tahoe CoreWiFi for Tahoe's airportd | native Tahoe donor + `golden-gate-userspace` (compat library) | [src/host-tools/tahoe-donors](../src/host-tools/tahoe-donors), [src/shims/corewifi](../src/shims/corewifi) |
| ARM-only programs | `hao-runtime` (`hao-runtime-fold-catalog` with the rebuilt shared cache), `hao-opencore` | [hao-runtime](https://github.com/lythka/hao-runtime) payload |
| Apple code identity of hao and re-signed programs | `golden-gate-userspace` (carrier in Security), `golden-gate-native-identities` | [src/shims/codeid](../src/shims/codeid), hao-runtime `libhao_codeid` |
| Boot time: no failing Aux KC build; kernel-manager helper and, before Setup, Setup's system service started early | `hao-opencore` (`auxKCAtBoot=false`), `golden-gate-launchd-warm` | [patches/golden-gate-launchd-warm](../patches/golden-gate-launchd-warm) |
| Live Text (Vision text recognition) | `metal-compiler-compat`, `golden-gate-live-text-shared`, `golden-gate-live-text-service` | [src/metal/live-text](../src/metal/live-text), [src/cache/metallib](../src/cache/metallib) |
| Metal argument buffers and ASTC textures (HD 4000) | `golden-gate-metal-argbuf` | [src/shims/argbuf](../src/shims/argbuf) |
| On-disk Metal libraries without the internal-build flag | `golden-gate-dyld-internal`, `hao-opencore` | [patches/golden-gate-dyld-internal](../patches/golden-gate-dyld-internal) |
| First login: account template and per-account caches | `golden-gate-user-template`, `golden-gate-user-seed` | [src/cache/seeds](../src/cache/seeds) |
| Shared cache rebuilt for this Mac, with prebuilt Swift metadata | `golden-gate-shared-cache-install`, `golden-gate-guest-region` | [src/cache/shared-cache](../src/cache/shared-cache) |
| Planar video and photo textures on the HD 4000 | `golden-gate-hd4000-planes` | [src/shims/hd4000-planes](../src/shims/hd4000-planes) |
| AV1 encoding for ARM-only programs | `golden-gate-av1-encoder-x86` | [patches/golden-gate-av1-encoder-x86](../patches/golden-gate-av1-encoder-x86) |
| Sidecar, AirPlay to Mac and Continuity Camera not refused by model | `golden-gate-model-gates-mbp92` | [patches/golden-gate-model-gates-mbp92](../patches/golden-gate-model-gates-mbp92) |
| Caches made ahead of the first start: fonts, icons, shaders | `golden-gate-font-registry`, `golden-gate-icon-caches`, `golden-gate-shader-caches` | [src/cache/seeds](../src/cache/seeds) |
| Deep sleep off; updates never on their own; services this Mac cannot run off | `golden-gate-deep-sleep-off`, `golden-gate-update-policy`, `golden-gate-unsupported-daemons` | [patches/golden-gate-deep-sleep-off](../patches/golden-gate-deep-sleep-off), [patches/golden-gate-update-policy](../patches/golden-gate-update-policy), [patches/golden-gate-unsupported-daemons](../patches/golden-gate-unsupported-daemons) |
| MS-DOS (FAT) and exFAT drives mount | `golden-gate-fat-kext-mount` | [patches/golden-gate-fat-kext-mount](../patches/golden-gate-fat-kext-mount) |
| The first language screen without a Metal GPU (generic image) | `generic-skip-hello` | [patches/generic-skip-hello](../patches/generic-skip-hello) |
| The `hao` command on the Mac | `hao-command` | [tools/hao](../tools/hao) |
| The installer's Recovery: display, sound, network, Wi-Fi, keyboards and their keys | `rec-display-ethernet`, `rec-audio`, `rec-wifi`, `rec-wifi-autojoin`, `rec-bluetooth-input`, `rec-brightness-keys` | [src/recovery](../src/recovery) |
| The installer's Recovery: OpenCore, start, language list, progress, sleep, Startup Disk, Python and Install macOS Golden Gate | `rec-opencore`, `rec-installer-startup`, `rec-language-list`, `rec-progress-phase`, `rec-power`, `rec-startup-guard`, `rec-python`, `rec-reinstall` | [src/recovery](../src/recovery), [src/installer/installer-boot](../src/installer/installer-boot) |
| macOS 27's own Metal on the HD 4000 (adapter in place of MetalOld) | `golden-gate-metal27` (opt-in, in no image) | [src/metal/adapter](../src/metal/adapter) |

[patches/README.md](../patches/README.md) describes the recipe format; `release/patches.py tracker` lists every
recipe with its digest, stage and proof.
