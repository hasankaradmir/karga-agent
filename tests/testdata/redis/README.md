# redis

Single Redis instance with persistent storage.

```bash
karga template my-redis tests/testdata/redis --set image.tag=7.4.2
```

| Value | Default | Description |
|-------|---------|-------------|
| `image.tag` | `7.4` | Redis image tag |
| `workload.restartPolicy` | `always` | `always`, `on-failure`, `unless-stopped` or `never` |
| `service.enabled` | `true` | A Service `redis` on the release network, how other workloads reach Redis |
| `service.port` | `6379` | Service port |
| `service.listener` | — | Expose Redis on this tcp gateway listener (the host's administrator adds it) |
| `storage.enabled` | `true` | Keep `/data` on a volume (retained on uninstall) |
| `config.maxmemory` | `256mb` | `maxmemory` in redis.conf |
| `config.maxmemoryPolicy` | `allkeys-lru` | `maxmemory-policy` in redis.conf |
| `resources.memory` | `512Mi` | Memory limit |
| `resources.cpu` | `1` | CPU limit |
