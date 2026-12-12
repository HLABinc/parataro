#!/bin/sh
# Integration checklist (notes only; this script does not start anything).
#
# 1. Use a disposable gateway, Hermes v0.23.5 home and boxd instance. Point
#    HERMES_DOCKER_BINARY at the built parataro-box and PARATARO_BOX_SOCKET at
#    the isolated boxd Unix socket. Do not use production home or containers.
#    Select backend docker and set docker_image to the installed ext4 tag.
#    Use Docker extra args ["--network", "parataro-box"] for the allowed network,
#    or docker_network: false with no network override for an isolated test.
#    For a read-only-binds boxd, use container_persistent: false, disable cwd
#    auto-mounts, and check that every explicit external bind is read-only.
#
# 2. From the staging gateway, call the shim's version, info --format
#    '{{.Driver}}', and image inspect IMG --format '{{.Id}}'. Expect a version
#    ending in (parataro-box), roomette, and a local digest, respectively.
#
# 3. In Hermes, invoke a terminal command printing to stdout and stderr with a
#    nonzero exit (e.g. printf out; printf err >&2; exit 7). Verify both output
#    strings and exit 7. Check the sandbox is reused where configured. Remove
#    only this test sandbox by ID; verify Hermes recreation on the next call
#    when persist_across_processes is enabled. Test a long interactive exec;
#    close stdin and confirm output remains readable until its exit. Terminate
#    another attached client and verify boxd/agent kill the guest process group.
#
# 4. After boxd supports the interactive run extension, directly smoke-test
#    binary stdin/stdout with the local image on the isolated socket:
#      printf 'a\000b' | "$HERMES_DOCKER_BINARY" run --rm -i --pull never \
#        --network none --entrypoint '' parataro-sandbox:1 cat | od -An -tx1
#    Expect 61 00 62; verify --rm removed the test guest. Test artifact fetch
#    from a non-denied sandbox path using Hermes MEDIA delivery (exec, not cp).
#    See COMPAT.md for ownership-handback restrictions and protocol needs.
:
