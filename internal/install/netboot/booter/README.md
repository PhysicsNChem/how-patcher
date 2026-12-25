# netboot

A server on the build Mac that starts a Mac's Recovery over the network and then gives that Recovery's installer an
image, read-only, after a handshake the user confirms on both screens. The target pulls the image over HTTP: no SSH
and no key on the target. The same installer reads a bundle from a USB stick or SSD when one is attached.

| File | What |
|---|---|
| `netboot-server.py` | The server: boot (DHCP/BSDP, TFTP, HTTP) and images (search, handshake, bundle files with Range). |
| `ipxe/` | The NetBoot booter's build: `build-ipxe.sh`, `embedded.ipxe`, `quiet-banner.patch`, `local-console.h`. |
| `tests/` | Server tests without root, and the pull tests (an install over HTTP into a file). |

The receiving end is `ssdinstall` ([src/installer/ssdpush](../ssdpush/README.md)); the Recovery's Reinstall macOS
([patches/rec-reinstall](../../../patches/rec-reinstall/README.md)) runs it.

## From hao

`hao create-installer --netboot --bundle DIR` ([docs/commands.md](../../../docs/commands.md#hao-create-installer),
`tools/hao/src/netboot.py`; firmware behaviour proven on MacBookPro9,2 only) is the user's way to run it: it lays out SRV from pinned pieces only and starts this server as root (`sudo -n`, after the one
password prompt) with `--once --plain --log`, in the foreground, never in launchd:

| SRV | The one piece it comes from |
|---|---|
| `tftp/snponly.efi` | input row `netboot_booter` (`release/build/build netboot-booter`, below), a release asset: no user builds it |
| `http/MacBookPro9,2/netrec.img` | `tools/hao/src/stick.py` `write_netrec`, from the USB installer's OpenCore (`installer.stick_inputs`) and Recovery (`installer.installer_recovery`) |
| `images/<id>` | a link to each `ssdimg bundle` folder `hao build-image` made for the model, unchanged (`FINISH.json` included) |
| `files/` (no `--bundle`; `--files`) | `hao.tar` (hao's files, `stick.hao_files`), `release.json` and its checksums and signatures, `mirror/sha256` -> the download cache after `installer.download`; the installer fetches them from `http://SERVER:PORT/files/` and sets `HAO_MIRROR=http://SERVER:PORT/files/mirror` (each file checked by its sha256); a row the release streams still comes from the internet |

`--files DIR` serves DIR read-only under `/files/` (Range; no listing, no hidden names, the clients that may boot),
and with it the search is answered for any model. `--plain` prints a few sentences (the MacBook Pro is starting, the installer's download, the image's transfer in
percent, done) and the handshake's question in plain words; the full log goes to `--log`. The target pulls: the
server only serves files, read-only, and only after the handshake; the erase is confirmed on the target.

## Running it

It runs in the foreground for one install and stops on Ctrl-C (or SIGTERM, `--max-minutes N`, or `--once` after
the target reports a verified install). It is not installed as a service.

```sh
# Boot the target's Recovery and offer the images (root: DHCP, TFTP and BPF need it)
sudo python3.14 -I src/installer/netboot/netboot-server.py --srv SRV --images BUNDLES [--once]
# Offer the images only (the target started its Recovery from a USB stick or SSD); no root
python3.14 -I src/installer/netboot/netboot-server.py --images BUNDLES [--http-port 8080]
```

- `SRV/tftp/snponly.efi`: the booter (`ipxe/build-ipxe.sh SRV/tftp`).
- `SRV/http/<model>/netrec.img`: a FAT disk image with OpenCore and the Recovery, per model (for example
  `MacBookPro9,2`). Only models with one get an answer, so other Macs never see a NetBoot server. The boot scripts
  (`boot.ipxe`, `<model>/boot.ipxe`) are generated unless SRV has its own.
- `BUNDLES/<id>/`: `ssdimg bundle` folders (`IMAGE`, `index.bin`, `stream.NNN`, `head.bin`, `tail.bin`). The folder
  name is the image's id (letters, digits and `. _ , + -`).

**A cable or a shared network.**
- *Direct cable* (the default): an Ethernet cable from the build Mac to the target. A wired port with link and no
  router's lease is served after 15 s; the server is the DHCP server on its own subnet (`--direct-net`, default
  `192.168.213.1/24`, added as an alias and removed when it stops). Once another DHCP server is seen on that wire, the
  port is never served this way again.
- *LAN* (`--lan`): both Macs on the same router. The router gives the addresses; the server answers only NetBoot
  (BSDP) and iPXE (ProxyDHCP), never DHCP. The cost: it holds UDP port 67 on every address while it runs, so virtual
  machines on the build Mac that use NAT (Virtualization framework, Internet Sharing) get no DHCP lease until it
  stops. `--allow-mac MAC` limits who may boot from it there.
- With `--images` only (the target started from a USB stick or SSD) neither applies: the target needs an address
  from the network it is on, and the search below finds the server.

Firmware behaviour is proven on the MacBookPro9,2 only. A firmware that lists the NetBoot image but does not select it
has been seen once and is not explained.

## Finding the server

`ssdinstall list-images --all` is the installer's one list: bundles on attached volumes (`source=volume`), then
every server the search finds (`source=network server=NAME`); `dhcp=1` marks the server that gave the target its
address, which on a direct cable is the server it started from. The installer looks for a bundle on attached volumes first. With none, `ssdinstall list-images --find` sends
`HAOFIND1 MODEL NONCE` (UDP, port 4012) to `255.255.255.255` and the subnet broadcast address of every IPv4
interface, and to each interface's DHCP server (on a direct cable that is this server). It repeats every 0.5 s for
3 s. A server answers `HAOHERE1 NONCE URL NAME` from the address the target reaches it on, only when it has an image
for MODEL. The user types no address, on a direct cable or a LAN. The answer is not trusted for anything but where to
connect: the handshake decides what is installed.

## The handshake

Messages (HTTP, `key=value` lines; `S` the server, `T` the target):

1. `T: GET /v1/images?model=M`. S lists its bundles for M: id, name, model, sizes and `digest`, the sha256 of the
   bundle's `IMAGE` (which carries the sha256 of `index.bin`, `head.bin` and `tail.bin`). No image bytes.
2. `T: POST /v1/request model=M image=ID`. S makes a session, draws a random 32-byte number `Ns`, and answers
   `session`, `digest` and `commit = sha256("hao-netboot commit v1\0" || Ns)`.
3. `T: POST /v1/nonce session nonce=Nt`, a fresh random 32-byte number. S takes it once, answers `reveal = Ns`, and
   shows the request on its terminal: the target's address, model, image and the code.
4. T checks `sha256("hao-netboot commit v1\0" || Ns) == commit`, else it refuses the server. Both compute
   `code = first 8 bytes of sha256("hao-netboot code v1\0" || digest || Nt || Ns), as a number, mod 10^6`,
   shown as `ddd ddd`.
5. The build Mac's user compares the code with the one on the target's screen and types `yes` (or `no`). T waits
   (`GET /v1/session/SID?wait=20`, `state=waiting|confirmed|refused|expired`). A request not confirmed within 15 min
   expires.
6. Only then does S serve `GET /v1/session/SID/{IMAGE,index.bin,head.bin,tail.bin,stream.NNN}` (Range). Before, every
   one of them is 403.
7. T fetches `IMAGE` and refuses it unless its sha256 is `digest`, the value the code was computed from. From there
   the checks of a local bundle: index, head and tail by the sha256 in `IMAGE`, every frame header against the index,
   every chunk's BLAKE2b-160 in the agent before it is written, the verify pass re-reading the disk.
8. The target's user confirms the erase on the target; the sheet repeats the code. Nothing is written before.
9. `T: POST /v1/session/SID/done ok=1|0`. S logs it; `--once` stops there.

What each side checks: S sends no image bytes for a session its user has not confirmed, takes one number per
session, and answers a session only from the address that opened it. T refuses a server whose revealed number does
not match its commitment, and an `IMAGE` (so an index, a head, a tail and frames) other than the one in the code.

What an attacker on the LAN can and cannot do:
- It cannot get an image installed that the build Mac's user did not confirm, unless the user confirms a code that
  differs from the target's. The server commits to its number before it learns the target's, and the target's number
  comes after the image's digest is fixed, so a machine in between that talks to both sides cannot choose its numbers
  or its image to make the two codes agree: each attempt matches with probability 1 in 10^6, and each attempt is a
  request both users see.
- It can answer the search and offer its own image. Its code then appears on the target only; the build Mac shows no
  request (or another code), and the user must not confirm the erase. The target's sheet says so.
- It can read the image as it crosses the network (plain HTTP, no secrecy), and with the session id it sniffed it
  can fetch the same files. The image holds nothing secret of the user's: it is what the build Mac built from public
  inputs.
- It can stop or slow the transfer (drop, reset, delay). The target retries; a frame is forwarded only whole and
  checked, so a damaged transfer stops with an error, never with a wrong disk.
- It can boot its own Recovery on a target that NetBoots on that LAN (BSDP is not authenticated), as anyone with a
  USB stick can. That Recovery is not this installer's to defend; `--allow-mac` only raises the bar for this server.

## Resuming

Frames are read in order from one ranged GET per stream segment. A frame that does not arrive whole (connection
dropped, 30 s without a byte) is read again from its own first byte on a new connection (`Range: bytes=SPOS-`, from
the index); a partial frame never reaches the agent. 60 attempts per frame, 1-5 s apart. `INFO network:` lines say
where it resumed; `DONE ... resumed` says it did.

## Measuring a link

`ssdinstall pull http://SERVER:PORT/v1/images/ID` runs the handshake and reads every frame, checking each against the
index, and writes nothing; `DONE pull_mbps=... cpu=...` is the network's rate and `ssdinstall`'s CPU. An install's
`DONE` line gives `write_mbps` and the CPU of `ssdinstall` and the agent. On loopback on an Apple-silicon build Mac a
10.7 GB bundle pulls at about 3.9-4.4 GB/s with under 2 s of CPU on each end, so a gigabit link (about 118 MB/s) is
the limit, not either program.

## Tests

```sh
python3.14 -I -B -m unittest discover -s src/installer/netboot/tests
```

`test_netboot_server.py`: UDP ports + 40000, no root: the :67 sockets leave bootpd's port free, TFTP replies leave
from the address asked, the direct-cable wait, LAN clients and `--allow-mac`, generated boot scripts.
`test_pull.py`: the server on loopback and this Mac's builds of `ssdinstall` and `ssdpush-agent` (zstd source as in
[src/installer/ssdpush](../ssdpush/README.md); without it the install tests skip): search and listing, no image bytes before
the confirmation, `pull`, an install over HTTP byte-equal to the same install from the folder, dropped connections resumed,
a refusal on the build Mac, a wrong code (an edited digest or number) refused, a bundle changed on the server after
the handshake refused, and the erase confirmation on the target.

## The booter

Pinned as the input row `netboot_booter` (`release/inputs/common`, release class `ours`): `python3.14 -I release/build/build
netboot-booter [--check]` runs the script below; the same source and compiler give the same file (two builds on an
Apple-silicon build Mac, 2026-11-30: sha256 000c5940...e1a both times). Homebrew's `x86_64-elf-gcc` is a cross
compiler for Intel and Apple-silicon Macs alike, so either can rebuild it; users download the pinned file.

Its corresponding source (GPL-2.0) is the row `netboot_booter_source`: `python3.14 -I release/build/build netboot-booter-source`
runs `ipxe/source-tar.py`, a deterministic `ipxe-v2.0.0-source.tar` of every file of iPXE at the pinned commit, with
`NOTICE.md` and `ipxe/`. A release publishes it beside the booter (release.json `"sources"`, `SHA256SUMS`).

`sh src/installer/netboot/ipxe/build-ipxe.sh [OUT]` (default `src/installer/netboot/build/tftp`) builds `snponly.efi`: iPXE v2.0.0
(commit `12798ec2`, cloned into `store/inputs/ipxe-src/ipxe` or `IPXE_SRC` if missing) as `snponly.efi`, which uses
the firmware's own network driver, with `embedded.ipxe` built in (DHCP only, no IPv6 wait; syslog to the server;
chain the server's `boot.ipxe`), `quiet-banner.patch` and `local-console.h` (no screen output). Needs Homebrew's
`x86_64-elf-gcc`; the build timestamp and id are fixed, so the same source and compiler give the same file.
iPXE is GPL-2.0: see [NOTICE.md](NOTICE.md).
