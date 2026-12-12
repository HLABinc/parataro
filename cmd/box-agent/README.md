# box-agent guest boot contract

Use Roomette v0.2.4 with `Kernel: roomette.Bundle`, `Sockets: vsock.New()`, and the `kwroot` ext4 as the **first disk** (`/dev/vda`). Attach a writable, per-guest `roomette.Overlay` over the read-only image. The artifact image `parataro-dev/sandbox-rootfs:1` contains `/parataro-sandbox_1.ext4` and `/parataro-box-init`; supply the latter's bytes as `Config.InitFiles["init"]`.

Optional `Config.InitFiles["parataro-box.json"]` is read from `/run/kw-lower/parataro-box.json` before the agent listens:

```json
{
  "mounts": [
    {"tag": "share0", "destination": "/root/.hermes/example", "readOnly": true}
  ],
  "tmpfs": {"/tmp": "rw,nosuid,size=512m"},
  "extraHosts": {"example": "172.31.250.42"}
}
```

Each `tag` must match a `roomette.Share.Tag`; also wrap read-only shares with `virtiofs.ReadOnlyFS` on the host. For a file bind, add `"file": true` and provide a read-only share whose root contains one regular file named `file`. Parent mounts are applied before children; child mountpoints must exist if their parent is read-only. Missing configuration means no extra mounts or host entries. A malformed config or a failed mount aborts startup.

The bootstrap mounts ext4 directly and pivots to it. Roomette's `kw/rc` configures local devices and applies addresses, routes, and DNS from the kernel command line (Roomette's default avoids an actual DHCP exchange). Pass `Network: nil` for an offline guest. Do not enable Roomette's shared host loopback. `tini` is PID 1 and reaps orphaned processes; it starts `box-agent`.

The guest console is discarded. Set `BOXD_DEBUG_CONSOLE=1` on boxd to copy it (kernel messages, boot failures, PID 1 output) to boxd's stderr.

Dial guest vsock port **1024**. The agent accepts one `boxproto` request per stream. Use `{"Op":"ping"}` for readiness and retry if the guest isn't listening yet. For `exec`, send `FrameStdinClose` to signal stdin EOF; closing or half-closing the transport before the final `FrameExit`/`FrameError` cancels the exec and kills its process group. An argv that cannot start sends `FrameError` after the OK handshake.

## Build

From the repo root, run `docker/sandbox-rootfs/build.sh`. The guest filesystem and binaries are always Linux/ARM64. The Go and ext4 build stages run natively on the Docker builder. The Python/package stage must execute ARM64 binaries: build on ARM64 Colima and ship the artifact image (`docker save` / `docker load`) to an amd64 NAS, or use an amd64 buildx builder with ARM64 binfmt/QEMU already configured. Set `BUILDX_PLATFORM=linux/amd64` on the amd64 builder to label the final image for its consumer (the payload is still ARM64). When shipping from the Mac, use `BUILDX_PLATFORM=linux/amd64` there as well.
