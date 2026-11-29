---
title: "vamos prune"
description: "Removing cached build results."
---

```sh
vamos prune
```

Removes all cached layer images and build artifacts, stored traces among them.
It retains pulled base images, recorded tag resolutions, and pins in `vamos.lock`.
Target history, which [explains why a target missed](../cache.md#why-a-target-missed), is kept
at least 90 days after its target was last built or reused, and a prune removes it once its target has been neither
built nor reused for 100 days.
A prune reports how many images, results, files, tool caches and target histories it removed, and warns about any
history it couldn't remove, which the next prune tries again.
To refresh a pulled image, run [`vamos update <pull-name>`](update.md).

With `--coordinator <URL>`, it prunes the coordinator's build cache instead,
and the cache repository of a coordinator that has one,
and every worker started with `--tool-caches` gives its next attempts caches that hold nothing written before the
prune, unless the coordinator's record store is restored to a state from before it.
The coordinator removes no tool caches itself and leaves its workers' container stores,
so its report counts no tool caches; a prune of `vamos coordinator --local` leaves the tool caches of standalone
builds on its store too:

```text
Removed 12 results, 40 files and 0 target histories from the build cache, and 5 image tags from the cache repository
```

See [tool caches on workers](../remote.md#tool-caches-on-workers) for how a full worker volume is recovered,
and how to restore a coordinator's record store.
