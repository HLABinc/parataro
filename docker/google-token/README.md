# Google token service

Mount the service-account JSON read-only at `/run/secrets/google-sa.json` (or set `PARATARO_GOOGLE_KEY`). It must be readable by the container's non-root UID 65532. Only the token service needs the key. Keep the unauthenticated `GET /token` on the private box network; don't publish port 8080 to the host.

The image health check runs `google-token health`, which checks `GET /healthz` on loopback without reading the key or calling Google. If you change the port (`google-token serve PORT`), pass the same port to `google-token health PORT`. A healthy probe does not confirm that Google token exchange succeeds.
