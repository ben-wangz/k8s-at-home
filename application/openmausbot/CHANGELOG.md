# Changelog

## Chart 0.1.12

- Add opt-in creation or selection of a dedicated Pod ServiceAccount. Token automount stays off by default and requires a ServiceAccount selection when enabled.
- Add a read-only `develop` namespace RBAC values example.
- Install SHA-256-verified `kubectl` v1.37.3 in builds of the server Containerfile. The chart keeps the default server image tag from 0.1.11.
