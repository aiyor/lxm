# How-To Guides

Task-oriented guides for getting a specific job done. Each guide is modular and reusable — find your task, follow the numbered steps, and adapt the example.

| Task | Page |
|---|---|
| Write and structure your manifests | [Authoring Manifests](author-manifests.md) |
| Share host directories with containers | [Mounting Host Directories](mount-host-dirs.md) |
| Give containers static networking | [Configuring Networking](configure-networking.md) |
| Manage host routes and member-homed L3 segments | [Managing Host Routes](manage-host-routes.md) |
| Publish host ports to containers and VMs | [Publishing Ports](publish-ports.md) |
| Proxy Unix-domain sockets between the host and containers | [Proxying Unix Sockets](proxy-unix-sockets.md) |
| Provision containers after boot | [Provisioning with Recipes](provision-with-recipes.md) |
| Bootstrap a base image | [Cloud-Init Bootstrapping](cloud-init-bootstrapping.md) |
| Snapshot and roll back safely | [Snapshots & Rollback](snapshots-and-rollback.md) |
| Target groups and name patterns | [Targeting with Selectors](fleet-selectors.md) |
| Garbage-collect orphaned containers | [Pruning Orphans](prune-orphans.md) |
| Drive lxm from CI/CD and scripts | [Automating in CI](automate-ci.md) |
| Run on a disconnected cluster | [Running on an airgapped cluster](airgapped-images.md) |
| Upgrade legacy configs | [Migrating from lxm v1](migrate-v1.md) |
| Diagnose host and fleet health | [Diagnosing with doctor](diagnose-with-doctor.md) |
| Secure remote endpoints and client certificates | [Securing Remote Trust](remote-trust.md) |
| Attach storage volumes to containers and VMs | [Attaching Storage Volumes](storage-volumes.md) |
| Get a shell or SSH into a container | [Interactive Shell & SSH](interact-shell-ssh.md) |
| Run scripts ad hoc | [Running Scripts](run-scripts.md) |
| Verify routing and data-plane health | [Verifying the Data Plane](verify-data-plane.md) |
| Manage raw Open vSwitch (OpenFlow, L3, SPAN, QoS) | [Managing Raw OVS](manage-raw-ovs.md) |

**If you want to understand the manifest format first:** read [Authoring Manifests](author-manifests.md) and the [Manifest Reference](../reference/manifest.md).

Each guide is self-contained: follow the numbered steps on one page, and use the links at the bottom to reach prerequisite guides and the exact reference sections it depends on.
