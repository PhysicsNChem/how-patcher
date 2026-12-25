# Commands

For anyone installing or running hao: what each `hao` command does, where it runs, what it asks and its options.

`hao` is the one command you type, on every Mac involved: the Mac that makes the installer (the build Mac), the
installer's Recovery on the Intel Mac, and the Intel Mac once macOS 27 is installed. `hao` on its own lists the
commands for where it runs, with the hao and macOS versions; `hao help --all` adds the developer commands;
`hao COMMAND --help` gives a command's options.

## Where hao lives

| Where | How you run it |
|---|---|
| The release download, on the build Mac | `curl -fsSL https://github.com/lythka/hao-patcher/releases/latest/download/hao \| sh` opens the hao app (make the installer, build and keep images, NetBoot, checks); with `HAO_CLI=1` before `sh`, or on a terminal it cannot draw on, it runs `create-installer` with plain questions; `... \| sh -s -- COMMAND` (or `sh hao COMMAND` with the file saved as `hao`) runs any other command. hao works in a folder `hao-vX.Y.Z` in the folder you run it from and brings its own Python and tools. |
| The installer, on its `HAO` volume | `/Volumes/HAO/hao`, with two launchers beside it: `/Volumes/HAO/install` (`hao install`) and `/Volumes/HAO/report` (`hao report`). The installer's window runs them for you. |
| The installed Mac | `/usr/local/bin/hao`, put there by the image's [hao-command](../patches/hao-command/README.md) recipe: the same hao as the installer's, with its own Python (macOS 27 has no working `python3`). |

Places used below: **build Mac** is any Mac, Intel or Apple silicon, running its own macOS (macOS 13 or newer, not one
running hao); **installer** is the installer's Recovery, started on the Intel Mac from the USB drive, an SSD or over
the network; **installed Mac** is the Intel Mac running macOS 27 with hao.

## The commands

`hao` lists these where they run:

| Command | Runs on | What it does |
|---|---|---|
| [`build-image`](#hao-build-image) | build Mac, installer | build the macOS 27 image, then install it over an Ethernet cable (recommended; not yet tested on hardware) |
| [`create-installer`](#hao-create-installer) | build Mac | make the USB installer for an Intel Mac |
| [`install`](#hao-install) | installer | install macOS 27 on this Mac |
| [`verify`](#hao-verify) | installed Mac | check every installed file against its manifest |
| [`verify-release`](#hao-verify-release) | build Mac, installer, installed Mac | check a release yourself: signatures, files, tag |
| [`explain`](#hao-explain) | build Mac | where a file comes from and every edit to it |
| [`run`](#hao-run) | installed Mac | an ARM program through hao, with diagnostics (-v, --stats, --interp) |
| [`cache`](#hao-cache-build) | installed Mac | build and verify the release shared cache (sudo; activation is separate) |
| [`aot`](#hao-aot) | installed Mac | the ahead-of-time caches: build (sudo), --status, --background, --clear |
| [`update`](#hao-update) | installed Mac | are newer definitions available for the runtime (changes nothing) |
| [`upgrade`](#hao-upgrade) | installed Mac | install the newest definitions without reinstalling macOS (--revert, --from FILE) |
| [`doctor`](#hao-doctor) | build Mac | is this Mac ready to make the USB installer: Python, macOS, disk space, downloads |
| [`status`](#hao-status) | build Mac, installer, installed Mac | hao on this Mac: release, macOS, SIP, install, caches, last stop |
| [`report`](#hao-report) | build Mac, installer, installed Mac | one file with what a developer needs, for a GitHub issue |

`hao help --all` adds these, which run anywhere:

| Command | What it does |
|---|---|
| [`detect`](#hao-detect) | this Mac's hardware, OCLP patch sets and packs, as a profile file |
| [`fetch`](#hao-fetch) | download or check every file a release pins |
| [`build-disk`](#hao-build-disk) | build macOS 27 onto an external SSD (sudo) |
| [`assets`](#hao-assets) | the assets folder a fresh clone builds from |
| [`inspect`](#hao-inspect) | original and patched files side by side |
| [`patch`](#hao-patch) | apply, list or revert pack overlays |

A command started where it doesn't belong stops and says where it runs (exit code 5).

**Not yet tested on hardware:** `create-installer --with-image`, `create-installer --netboot` (with and without an
image), `build-image`, `build-disk`, `install --from-bundle` and `patch --live`.

## Recommended: build the image, install over a cable

Not yet tested on hardware. For a MacBook Pro (MacBookPro9,2) and a second Mac with an Ethernet cable (an adapter
works): `hao build-image` builds the macOS 27 image on the build Mac; when it is done, the build Mac serves the
installer and the image for this one install (the same server as
[`create-installer --netboot`](#over-an-ethernet-cable---netboot)); you restart the MacBook Pro holding N, and it
pulls the image and installs it. The USB installer ([`create-installer`](#hao-create-installer)) and building on the
Intel Mac itself (`--with-image`, or `build-image` in the installer) are the alternatives.

```sh
curl -fsSL https://github.com/lythka/hao-patcher/releases/latest/download/hao | sh -s -- build-image
```

### hao build-image

Runs on: the build Mac, or the installer (its window offers it).

```sh
hao build-image [--target mbp92|generic] [--shared-cache rebuilt|stock] [--to FOLDER] [--deliver netboot|none] [--dry-run]
```

Not yet tested on hardware. Builds the macOS 27 image (the shared cache rebuilt and checked, when chosen) and packages
it as an image bundle, the one format every way of installing reads: a drive, or the network. Run it as yourself, as
for `create-installer`: it asks for your password once, before the long work, and uses it only for the step that needs
it (assembling the image); everything else runs as you. It asks first:

1. Which patch set: MacBookPro9,2 (MacBook Pro 13-inch, Mid 2012), generic (software graphics, for virtual machines
   and non-Apple PCs), or another Intel Mac by its Model Identifier (`--model`; [composed](layout.md#composed-targets),
   not proven).
2. Where the image goes: this Mac's disk (the `hao-images` folder in your home folder), a mounted external drive,
   or, in the installer, the installer's own drive. On a drive, its working files and downloads go on that drive too.
3. For MacBookPro9,2 on a build Mac: whether to install it on the MacBook Pro over an Ethernet cable when it is built
   (recommended). Yes runs `create-installer --netboot --bundle` with the new image: it serves one install and stops
   when the MacBook Pro reports it is done.
4. Which shared cache, for MacBookPro9,2 ([the shared cache](#the-shared-cache)); then your password.

Its files come from the release, as `create-installer`'s do: every file `release.json` pins is downloaded and checked
against its sha256, and the rest is made on this Mac from Apple's downloads. In the installer's Recovery it builds the
whole image. On a build Mac's everyday macOS it builds all but two parts, which macOS allows only in the installer's
Recovery (the system's firmlinks and the start-up snapshot): the image records them, and the Intel Mac makes them after
it writes the image.

| Option | |
|---|---|
| `--target mbp92 \| generic` | the patch set (asked when not given) |
| `--shared-cache rebuilt \| stock` | the shared cache (asked when not given) |
| `--to FOLDER` | where the image bundle goes (asked when not given) |
| `--deliver netboot \| none` | serve the bundle over the network when it is built, or not (asked when not given; firmware behaviour proven on MacBookPro9,2) |
| `--release FILE` | the release.json to take the files from (default: the one beside hao) |
| `--cache DIR` | where downloads are kept (default `~/Library/Caches/hao`; with `--to` a drive, `hao-downloads` on it) |
| `--inputs-from DIR \| URL` | the build's inputs from an assets folder, or a server offering one (the build Mac's NetBoot server), instead of the release's downloads |
| `--dry-run` | ask the questions and show the plan (each download, each file made on this Mac); build nothing |

For developers, `hao build-image REPO` builds in the arm64 builder VM and commits the image to the image repository
REPO (`--model`, `--profile NAME`, `--assembly`, `--assets DIR`, `--export FILE`); `--here` builds on this Mac
without the VM, and `--here --bundle` makes the bundle folder REPO. See [Building an image](building.md).
`--profile blank` builds the [blank image](layout.md#blank-image), the OS layer every image shares; it starts no
machine by itself, so `install` and `create-installer` refuse it.

Example: `curl -fsSL https://github.com/lythka/hao-patcher/releases/latest/download/hao | sh -s -- build-image --target mbp92 --dry-run`

## Make the installer

### hao verify-release

Runs on: the build Mac, the installer, the installed Mac. Read only.

```sh
hao verify-release [vX.Y.Z | FOLDER] [--offline] [--cache DIR]
```

Checks that the release files are the ones the project published: the signatures on `SHA256SUMS` and `release.json`
against the keys hao carries (for a release that is not signed, `release.json` against the published `SHA256SUMS`),
every file present against its sha256 (with the downloads in `~/Library/Caches/hao`), that `release.json` names the
installer's Recovery patch set (each recipe by digest, built from rows the release pins), and that the public tag is
the commit `release.json` names. With `vX.Y.Z` it downloads that release's `release.json`, `SHA256SUMS` and their
signatures from hao-patcher's GitHub release first, and checks that `SHA256SUMS` lists `hao` and `hao-vX.Y.Z.tar`;
with a folder it checks the files there, or an installer drive (`/Volumes/HAO`). On the installer, plain
`hao verify-release` checks that drive. One line per check: PASS, FAIL, or SKIP with the reason (SKIP means not
checked). Any FAIL exits 4: don't go on.

| Option | |
|---|---|
| `--offline` | no network: the tag is not looked up (`vX.Y.Z` needs the network) |
| `--cache DIR` | the downloads to check as well |

Example: `hao verify-release v0.0.1`

### hao doctor

Runs on: the build Mac. Read only.

```sh
hao doctor [--for create-installer | ci | release] [--offline]
```

Checks the Python running hao (the release's own, through `sh hao`), the release's pinned Metal tools, the macOS
version, the free disk against the release's peak, that each download URL answers, and that each download has a
mirror. A failing check names its fix; any failure exits 5. `--for release` also requires the exact Xcode version and
a mirror for every download.

| Option | |
|---|---|
| `--for create-installer \| ci \| release` | the checks for that use (default `create-installer`) |
| `--offline` | skip the network checks |
| `--release FILE` | the release.json to check against (default: the one beside hao) |
| `--cache DIR` | where downloads go (default `~/Library/Caches/hao`) |

Example: `curl -fsSL https://github.com/lythka/hao-patcher/releases/latest/download/hao | sh -s -- doctor`

### hao create-installer

Runs on: the build Mac.

```sh
curl -fsSL https://github.com/lythka/hao-patcher/releases/latest/download/hao | sh -s -- [create-installer] [/dev/diskN] [--model MODEL | --profile FILE] [--unproven] [--dry-run]
```

`hao` is the file the [install command](install.md) downloads and runs; it names one release, and every other file it
takes comes from that release or from the publisher `release.json` pins. Run it as yourself, not with `sudo`, in
Terminal (it asks its questions there): it brings its own Python and build tools, checks the release's files against
`SHA256SUMS` and `release.json` before it runs any of them, and asks for your password once to erase the USB drive and
prepare automatic startup. With no command it runs `create-installer`. Running the `hao` inside its work folder
directly is not supported: it lacks those tools and stops.

A signed release carries `release.json.sig` and `SHA256SUMS.sig`, checked against the release key
`SHA256:HPvLz28RozOa/bJ+7bJ0ha4s27LBEjQ/B3TxSqQCdek`. A release that is not signed has no signature files: `hao`
says so, and the checksums are the only check.

It asks:

1. Which Mac the installer is for: a proven model (the first is the default), this Mac (on an Intel Mac), a profile
   file from `hao detect`, the generic image when the release carries one, or another Intel Mac by its Model
   Identifier. A Mac without a reviewed target gets one [composed](layout.md#composed-targets) from OCLP's model data:
   its own OpenCore build, and the hardware support this release has an overlay for (the other Ivy Bridge Macs get the
   MacBookPro9,2's; others get software graphics and Ethernet, each named on screen). It is not proven, so it needs
   `--unproven`. A CPU without SSE4.2 and POPCNT is refused (exit 5) before anything is written.
2. Which USB drive to use. Only external drives are listed; one too small, or one holding hao's own files, is listed
   with the reason and cannot be chosen.
3. The drive's name, typed, before it is erased; then your password, once.

Then it downloads what the release pins (each file checked against its sha256), prepares the fixes for that Mac, and
writes the USB drive: OpenCore and the Recovery on `HAOBOOT`, hao and the installation files on `HAO`. It ends with
what to do on the Intel Mac.

| Option | |
|---|---|
| `/dev/diskN` | the USB drive (asked when left out) |
| `--model MODEL` | the Mac to build for, for example `MacBookPro9,2`; another Intel Mac in OCLP's model table is composed |
| `--profile FILE` | a profile from `hao detect`, for a Mac that is not a proven model; or an image by name: `generic` (software graphics, a test baseline) |
| `--unproven` | go on with a Mac hao has not proven (without it, exit 5); kept in the install record |
| `--dry-run` | ask the questions and show the plan; write nothing |
| `--plan` | print the disk space each stage needs (this Mac, the drive) and stop |
| `--confirm DISK` | the typed confirmation, given ahead (scripts) |
| `--release FILE` | the release.json to download from (default: the one beside hao) |
| `--cache DIR` | where downloads are kept (default `~/Library/Caches/hao`) |
| `--minimum-bytes N` | the smallest USB drive accepted |
| `--keep-kit` | keep the prepared installation files on this Mac (default: removed once the USB installer is written and checked) |
| `--opencore EFI` | your own OpenCore EFI folder (a PC, or a Mac with its own OpenCore): shows what hao adds to it (kexts, boot arguments, SIP, two settings) and that your ACPI, SSDTs, device properties, SMBIOS, Booter and UEFI sections stay as they are; then the image is [blank](layout.md#blank-image) with your OpenCore as its start-up files, and the USB installer starts with it too. Your boot arguments are kept, hao's added after them (`opencore-user`). Its SMBIOS model names the machine; not proven, so `--unproven`. What other machines needed in their config: [own-opencore.md](own-opencore.md) |
| `--opencore ESP.tar` | (developers) the USB installer's EFI partition from this tar instead of the kit's |
| `--with-image` | an SSD that holds the installer and the macOS 27 image (below) |
| `--shared-cache rebuilt\|stock` | with `--with-image`: [which shared cache](#the-shared-cache); asked when not given |
| `--bundle DIR` | an image `hao build-image` made: put on the drive instead of the installation files; with `--netboot`, below |
| `--netboot` | no drive (below; firmware behaviour proven on MacBookPro9,2) |
| `--lan` | with `--netboot`: both Macs on the same router instead of a cable between them |
| `--allow-mac MAC` | with `--netboot --lan`: only this Ethernet address may start from this Mac (repeatable) |

Example: `curl -fsSL https://github.com/lythka/hao-patcher/releases/latest/download/hao | sh -s -- create-installer --model MacBookPro9,2 --dry-run`

#### One SSD for everything: `--with-image`

```sh
hao create-installer --with-image [/dev/diskN] [--shared-cache rebuilt|stock]
```

Not yet tested on hardware. For installing without a second Mac later: the drive holds the installer and, after the
Intel Mac builds it there, the macOS 27 image. Besides the questions above it asks which shared cache to use. Started
from the SSD, the Intel Mac builds macOS 27 on the SSD itself (the shared cache rebuilt and checked there; nothing on
the Mac's own disks changes), packages it, then asks which disk to install it on, writes and checks every part of it,
and restarts. The SSD needs room for the installer, the image and its package: at least 200 GB for this release with
the shared cache rebuilt, 170 GB with Apple's (a 256 GB SSD either way); `--plan --with-image` prints each part. The
package stays on the SSD, and `/Volumes/HAO/install --from-bundle FOLDER` installs it again without building.

#### Over an Ethernet cable: `--netboot`

```sh
hao create-installer --netboot [--bundle DIR]... [--lan [--allow-mac MAC]...] [--dry-run]
```

Not yet tested on hardware. For a MacBook Pro (MacBookPro9,2; the generic image is never offered this way). No drive
is written: hao asks for your password once, makes the same installer as a network start-up image on this Mac, and
waits for the MacBook Pro. It tells you what to do: connect an Ethernet cable from this Mac to the MacBook Pro (an
Ethernet adapter works), restart the MacBook Pro holding N, choose Install macOS Golden Gate, the image and the disk
there and click Install. When the MacBook Pro shows a code, check this Mac shows the same code and type `yes`. This
Mac only offers files, read-only: the MacBook Pro takes them and checks every part it writes. Nothing stays running
or installed on this Mac.

- **With an image** (`--bundle DIR`: the folder `hao build-image` made, or a folder of them; repeatable): the MacBook
  Pro installs that image. hao stops by itself when the MacBook Pro reports the install is done (Ctrl-C stops it
  sooner).
- **Without an image**: this Mac serves the installer only, and the MacBook Pro builds its image itself
  ([`hao build-image`](#hao-build-image), chosen in the installer, onto a drive attached to the MacBook Pro). hao
  first downloads every file the release names (as for a drive) and offers them with hao and `release.json`,
  read-only; the MacBook Pro checks each file's sha256, so the cable is all it needs. It serves until you press
  Ctrl-C.

Example, in the `hao-images` folder of your home folder: `hao create-installer --netboot --bundle macOS27-26B131-mbp92`

## Install

### hao install

Runs on: the installer. The installer's window starts it for you; this is the same command typed in its Terminal.

```sh
/Volumes/HAO/install [/dev/diskN] [--dry-run] [--resume FOLDER] [--no-restart]
```

Checks this Mac against the release, asks which disk, and needs `ERASE` typed. A Mac without a reviewed target is
composed again from what `hao detect` finds; when it differs from the Mac the installer was made for (model, board id,
OCLP patch sets), install stops (exit 5) before anything is written. Then it installs in the eight steps
the [install guide](install.md#during-installation) lists, and ends with the time it took and the log.

| Option | |
|---|---|
| `/dev/diskN` | the internal disk (asked when left out) |
| `--dry-run` | check the Mac and the disk and show the steps; write nothing |
| `--resume FOLDER` | continue a failed install at the step it stopped in (`/Volumes/HAO/hao-install-DATE`), when that step can run again |
| `--no-restart` | stay in the Recovery when the install is done (default: restart after a 10 s countdown) |
| `--from-bundle FOLDER` | install a macOS 27 image built before (on an SSD made with `--with-image`, `hao-install-DATE/bundle`) without building it again: ask the disk, write and check it, finish |
| `--model MODEL`, `--profile FILE`, `--unproven` | as for `create-installer` |
| `--confirm WORD` | the typed confirmation, given ahead (scripts) |

Example: `/Volumes/HAO/install --dry-run`

### The shared cache

Rebuilding the shared cache is optional, and the default: `hao build-image` (and `create-installer --with-image`)
asks, or takes `--shared-cache rebuilt` or `--shared-cache stock` ahead. With Apple's shared cache nothing below
happens: the internal disk needs 60 GB instead of 110 GB, and the install is quicker; apps start slower.

`hao install` builds this Mac's shared cache before the first start-up (the step **Building system libraries**). It
needs 55 GB free on the internal disk while it works and 40 GB afterwards; its working files are removed in between.
The step can take hours.

If the install stops while the cache is being built, `--resume` continues it, and a cache already built is checked
again before it is used. Once the cache is being installed, a stopped install starts again from an empty disk. A cache
that does not match stops the install; hao never falls back to another cache without saying so.

## Check

### hao status

Runs on: the build Mac, the installer, the installed Mac. Read only.

```sh
hao status [--log json]
```

hao's release, where it runs, macOS and its build, the Mac, SIP and the boot arguments, the install record and live
patches, the ahead-of-time caches, and the last command that stopped.

### hao verify

Runs on: the installed Mac. Read only.

```sh
hao verify [ROOT] [--manifests FILE|DIR]...
```

Checks every installed pack file (sha256, mode, owner, flags) against its manifest and lists the ones that differ
(exit code 4 when any does). ROOT is the system to check (default: this Mac); the manifests are the ones the image
installed, unless `--manifests` (repeatable) names others.

Example: `hao verify --show`

## Report a problem

### hao report

Runs on: the build Mac, the installer, the installed Mac.

```sh
hao report [--output FILE]
```

Writes one text file for a GitHub issue: hao's version, this Mac, its `hao detect` profile, the last command's log and
the install record. Serial numbers, hardware UUIDs, computer, user, Wi-Fi and disk volume names, e-mail, IP and
hardware addresses are removed before it is written; read it before you share it. From the installer, click Save Report on
the installer's failure page, which writes into the drive's `reports` folder; in that Recovery the report also
holds the installer's own logs.

| Option | |
|---|---|
| `--output FILE` | the file to write (default `hao-report-DATE.txt` in this folder) |

Example, on the build Mac: `curl -fsSL https://github.com/lythka/hao-patcher/releases/latest/download/hao | sh -s -- report`

### hao explain

Runs on: the build Mac, from the release download or a checkout (the installed Mac's hao does not carry the recipes
it reads). Read only.

```sh
hao explain [PATH | NAME | RECIPE]
```

Where a file comes from (Apple, OCLP, macOS 26 Tahoe or hao) and every edit made to it, with its bytes and its reason.
With no argument, every declared file.

Example: `hao explain hao-command`

## On the installed Mac

### hao run

Runs on: the installed Mac.

```sh
hao run [-v | -vv] [--interp] [--stats] [--allow-unsigned] PROGRAM [ARGS]
```

ARM-only programs run when you start them as usual; `hao run` is for the runtime's diagnostics: `-v` and `-vv` print
what it does, `--stats` prints counts at exit, `--interp` uses the interpreter only, `--allow-unsigned` runs an
unsigned program. The program's output and exit code are its own. Under `sudo`, `-v` is ignored.

### hao aot

Runs on: the installed Mac.

```sh
sudo hao aot                 # build the caches of the programs the release ships; valid ones are skipped
hao aot --status             # valid, missing and stale caches, and the start-up job
sudo hao aot --background    # the same build, detached, at background priority
sudo hao aot --clear         # remove the caches; the start-up job builds them again
```

The runtime's ahead-of-time caches make ARM programs start faster. They are in `/private/var/db/hao`, which every user,
root and the system's services read, so building and removing them needs your password. A start-up job (`hao.aot`)
builds them once after the first start-up and again after each runtime update; `hao status` shows how far it is.

### hao update

Runs on: the installed Mac.

```sh
hao update                   # what is in use, and whether newer definitions exist for this Mac; changes nothing
```

The runtime's definitions describe macOS 27's programs and libraries to hao-runtime. Newer ones come out between
releases. `hao update` reads the signed list of them and the release's own `release.json`, and says which definitions
are in use, which are kept for `--revert`, and the newest ones for this Mac's macOS build and this runtime. It asks
for no password. When there are some, it says "new definitions available" and their version; when there are none,
"no newer definitions are available".

### hao upgrade

Runs on: the installed Mac.

```sh
hao upgrade                  # install the newest definitions; asks for your password once
hao upgrade --revert         # put the previous definitions back
hao upgrade --from FILE      # definitions downloaded on another Mac: FILE and FILE.sig side by side, no network
```

Installs newer definitions without reinstalling macOS. Run it as yourself, not with sudo: it asks for your password
once, to write `/Library/Application Support/hao/definitions`. Before installing, hao checks the file (a
`<build>-<version>.haodefs`) against its signature or the sha256 the signed list gives, checks that it is for this
Mac's macOS build, and has the runtime check it (`/usr/libexec/hao --defs-check`). It then shows what the runtime
accepted and says "definitions installed". The definitions they replace are kept, one set only, for
`hao upgrade --revert`. Quit and reopen open apps to use the new definitions; apps started afterwards
use them already. No restart is needed.

`hao upgrade` installs definitions only; it never replaces the runtime. Definitions that need a newer runtime are
reported and not installed: install a newer hao release first.

### hao cache build

Runs on: the installed Mac.

```sh
sudo hao cache build --release /path/to/release.json --dry-run
sudo hao cache build --release /path/to/release.json
```

Builds and verifies the shared cache pinned by the release. The release supplies the offline builder and compressed
Swift catalog (about 27 MB combined). The command reads Apple binaries from this Mac, requires the exact release build
and 55 GB free, keeps the Mac awake, and checks the resulting UUID and every cache file's SHA256. Xcode is not needed.
Each attempt gets a separate folder in the workspace and a `build.log`. A failed attempt can be restarted with the
same command. A successful attempt prints where the checked cache is and saves `result.json` in its workspace.

This command **builds and checks only**. It does not activate the cache or change the running system. Do not copy
its output over the running cache.

| Option | |
|---|---|
| `--release FILE` | the release.json (default: the one beside hao) |
| `--work DIR` | a root-owned workspace (default `/private/var/db/hao/cache-build`) |
| `--assets-from DIR \| URL` | take the release's files from this folder or URL prefix |
| `--dry-run` | check and show the plan; build nothing |

#### Developers: the family on a build Mac, the live cache loop and region files

In a checkout, `hao cache` also takes the developer operations of `tools/hao/src/cacheloop.py` (the cache loop on a
dev image) and a build from views instead of the installed Mac. Together with `make guest-region` (through
`release/guest-region`) they are the native half of the metadata loop: guest records are captured and exported
outside this repository, which only calls these commands.

```sh
hao cache build --views SYSTEM OS APP DATA --work DIR [--pin] [--seed STORE] [--pack BUNDLE]
hao cache live --family BUNDLE --ssh "ssh -i KEY root@ADDR" [--steps push,stage,apply,restart,confirm,region]
               [--file REGION] [--restart auto|none] [--recovery-ssh CMD] [--record FILE]
sudo hao cache region --file REGION [--for booted|applied]      (on the dev image; --revert puts the last one back)
release/guest-region FAMILY [--catalog ID=CATALOG.json]... [--expect SHA256]
release/guest-region --check [FAMILY]          (make it again from the rows; compare with the region row)
release/guest-region --classify                (class the listed catalog rows private-input)
```

- `build --views` builds the family of `release/cache-rebuild/26B131.json` on this Mac without the builder VM:
  the views (the image's System, OS cryptex, App cryptex and Data before the fold) are audited against
  `26B131-inputs.json` first (sha256, or code identity where a row gives one), then the pinned `shared_cache_builder`,
  `swift_metadata_catalog` and guest catalog rows build it, as the image's cache step does. A family the spec pins
  must come out byte for byte; another one stops, unless `--pin` writes its UUID and hashes into the spec.
  `--seed` keeps it in the family store golden-run and `build-image` take it from (`store/cache/shared-cache`);
  `--pack` makes the cache-loop bundle (the family as clones, the fold code, the `python_x86_64` row's Python and
  the `cache-loop` launcher). `DIR/result.json` records the rows, the inventory, the views and the outcome.
- `live` drives the cache loop on a booted dev image from this Mac: it copies the bundle, runs `cache-loop stage
  --live` as a one-shot launchd job (about 21 minutes while the Mac is in use), checks the target staged this
  bundle's family, applies it and restarts. A Mac whose firmware default is a NetBoot Recovery may come back from
  the internal disk by itself or in the Recovery, so the restart continues from wherever it lands: the image from a
  new boot, or the Recovery (`--recovery-ssh`), where the internal disk's OpenCore is blessed for one boot. It then
  waits for the confirm daemon and stops unless the booted cache is the bundle's. The region step installs a region file afterwards. Each step's result goes into
  `--record`; `--steps` resumes a stopped run. The bundle's launcher passes `--bundle` to every operation, so `apply`
  and `confirm` check that the staged or applied family is that bundle's.
- `region` puts a guest-record region file (`<cache UUID>.region`, header checked) into `/private/var/db/hao`,
  root:wheel 0644, for the booted cache or the family applied for the next boot. Processes read it at their next
  launch; no restart. The file it replaces is kept for `--revert`. Sandboxed programs cannot read
  `/private/var/db/hao`: their records reach them only through the image's `usr/lib/hao/aot` copy (the pinned
  region row and recipe golden-gate-guest-region).
- `release/guest-region --catalog ID=FILE` pins an exported guest catalog as row `swift_guest_catalog_ID` (stored
  under `store/artifacts/swift-guest-catalogs-26B131-DATE/`, added to `26B131-guests.txt` in order) and then makes
  and pins the region file from every guest row. `--expect` refuses a region with other bytes than the one the
  export made from the same catalogs, leaving every row as it was. A pinned catalog row is classed `private-input` in
  `release/release-classes.json` (never published); the region file is `harvested`, shipped for the MacBookPro9,2
  only, and release-cut runs `--check` before shipping it. The region folder keeps `build.json` (producer commit and
  rows) and `report.json` (the producer's report: why each record is left out and what it is missing).

## Developer commands

These are listed by `hao help --all` and run anywhere; most of them read a hao checkout (a clone of hao-patcher).
[Building an image](building.md) covers the build, and [tools/hao](../tools/hao/README.md) the code.

### hao detect

```sh
hao detect [--out FILE] [--compose DIR]
hao detect --model MODEL --compose DIR
```

Read only. Run on the Intel Mac (in its installer or an installed macOS): its model, board id and devices, the OCLP
patch sets they need and the packs that follow, written as a profile file (default `hao-profile-MODEL-DATE.json` in
this folder) for `--profile` on the Mac that makes the installer. It also prints the verdict for this release: proven,
composed (hao can build it, not proven), with hardware left out (each item named), not a Mac hao has data for (the
generic image or your own OpenCore), or not supported (the CPU), with what works and what does not.

`--compose DIR` also writes this Mac's build target, `DIR/targets/NAME.json` and its OCLP profile `DIR/oclp/NAME.json`,
composed from OCLP's model table (`src/host-tools/oclp-hardware/models.json`) and the packs it detects, and says how
far hao supports it: proven (the MacBookPro9,2: its reviewed target, byte for byte), composed, partial (hardware no
pack covers is left out: a GPU then runs in software, Wi-Fi stays off), generic (a PC or VM) or unsupported (a CPU
without SSE4.2 and POPCNT). `--model MODEL` composes without the Mac. [Design](design/generalize.md).

### hao fetch

```sh
hao fetch RELEASE.json [--cache DIR] [--verify] [--host-check] [--assets-from DIR|URL]
```

Downloads every file the release pins (Apple's and third-party downloads, and the release's own assets) into the
content-addressed cache (default `~/Library/Caches/hao`), each checked by size and sha256. `--verify` only checks
what is there; `--assets-from` takes the assets from a folder or mirror first; `--host-check` checks this Mac's tools
first.

### hao build-disk

```sh
sudo hao build-disk /dev/diskN (--model MODEL | --profile FILE) [--dry-run] [--confirm diskN]
```

Not yet tested on hardware. Builds macOS 27 directly onto an external SSD, which then starts the Intel Mac (hold
Option). It checks the disk (whole, physical, external, not this Mac's own, big enough) and asks for its name typed
before erasing. It needs root, System Integrity Protection's filesystem protection off and AMFI relaxed, as the
installer's Recovery starts: on a Mac's everyday macOS it stops before writing. `--kit DIR` takes prepared
installation files, `--work DIR` names the working folder.

### hao assets

```sh
hao assets make DIR --model MODEL [--store STORE]
hao assets check DIR --model MODEL [--here]
hao assets index DIR
```

The assets folder: every input an image build reads, laid out as a checkout's `store/`, so a fresh clone builds from
it (`hao build-image REPO --assets DIR`). `make` fills a new folder from a store, `check` checks that every input is
there with its pinned sha256 (`--here`: for a build without the builder VM), and `index` writes `assets.json` (every
file with its size and sha256), which a server offers to `build-image --inputs-from URL`.

### hao inspect

```sh
hao inspect STORE PATH
```

Read only. A file's original and patched forms side by side, from the edit engine's artifact store.

### hao patch

```sh
hao patch OVERLAY... --root ROOT [--state DIR] [--installer] [--dry-run]
hao patch --revert --root ROOT [--id ID]
hao patch --list [--root ROOT | --live]
hao patch --probe
sudo hao patch OVERLAY... --live [--dry-run] --i-have-a-backup
```

Applies pack overlays to a folder or, with `--live`, to the running Mac. Only files whose sha256 differs are written,
each checked before and after; replaced files are backed up and new ones recorded, so `--revert` undoes both.
Without `--installer`, changes that need the installer's Recovery (kernel collections, the shared cache, boot files)
are listed and not applied. On the running Mac the System volume is written directly and started as a new snapshot
after a restart; `--revert --live` starts the snapshot that ran before. Not yet tested on hardware: it refuses to
write to the running Mac without `--i-have-a-backup`; `--dry-run` and `--probe` only read.

## Output

Every command takes the same detail levels:

| Flag | Shows |
|---|---|
| `--quiet` | progress and the questions only |
| (none) | each step and its check |
| `-v` | one line per file or fix |
| `--show-edits` | every edit, with its origin, bytes and reason, and the hardware detection |
| `--log json` | one JSON event per line and nothing else |

On a terminal hao draws with [Rich](https://github.com/Textualize/rich): the step being worked on stays at the bottom
with the overall progress, and the run ends with a summary. In a pipe or a log, or with `NO_COLOR` set or
`TERM=dumb`, it prints the same steps as plain lines. Everything the tools hao runs print goes to the command's log
(`~/Library/Logs/hao`, `/Library/Logs/hao` as root, or `logs` on the USB installer), which a failure names.

| Variable | |
|---|---|
| `NO_COLOR` | no colour and no redrawn lines |
| `HAO_THEME=dark\|light` | the colours for the terminal's background (otherwise hao asks the terminal) |
| `HAO_ASCII=1` | ASCII spinners and bars |
| `HAO_RECORD=FILE.svg` | save the finished screen as SVG (or HTML for `.html`) |

## Exit codes

| Code | |
|---|---|
| 0 | done |
| 1 | stopped safely (the report says what was left untouched) |
| 2 | the command line is wrong |
| 3 | not enough space, or the wrong drive |
| 4 | a file did not match its sha256 |
| 5 | refused: the wrong Mac or place, or it needs your password |
