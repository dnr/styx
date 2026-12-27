
# Styx

## Introduction

Styx is an alternate binary substitution mechanism for Nix.
It does three interesting things to reduce bandwidth and local disk usage:

- Storing common chunks of data only once on local disk.
- Using differential compression to reduce bandwidth usage.
- Fetching package file data on-demand.

It's currently experimental,
though I've been using it on my personal machines for a while with no major issues.
If you want to try it, skip down to the bottom.

### Motivation

Before explaining exactly what it does and how it works, let me motivate things
a little:

We all know that Nix uses a ton of storage and bandwidth. This is because of how
it works: each package contains absolute references to its dependencies, so if
package with dependents changes all the packages that depend on it have to
change also. If a package near the root of the dependency tree (e.g. glibc or
systemd) changes, pretty much everything changes.

When a package changes, you have to download a nar file containing that package.
The nar file is compressed with xz or zstd, which is as good as it gets for general
purpose compression, but it can only eliminate redundancy within the package,
not across packages or versions of a package.

When a package's dependency changes without any other change, the new version is
usually very similar to the old one. Small version bumps produce slightly bigger
changes but often still quite small. Nix's binary fetching and storage mechanism
can't take advantage of any of that, though, it always downloads a full
xz-compressed nar. If we could take advantage of the similarities of data across
versions of a package, we could save both bandwidth and storage space.

My first try at seeing if I could improve this situation was
[nix-sandwich][nxdch], which does differential compression for nar downloads.
This works surprisingly well! But it has a bunch of limitations: it struggles
with large packages, and it does nothing to improve the situation with local
disk storage. I wanted to use some of those ideas but also try to address the
storage problem at the same time.

### Storage

Nix's optimize-store works by hard-linking files. This provides some benefit,
but only if the whole file is identical. Files that are very similar, even the
same except for a few changed hashes, get no benefit at all.

To do better we have to take advantage of common data within files. Some modern
filesystems like btrfs provide a way to share extents (block-aligned ranges of
files). If we combined that with differential-compressed downloads, that would
address both parts of the problem.

### On-demand

But there's another obvious way to reduce bandwidth and storage:
not downloading or storing files that aren't used. For various reasons,
it's common for packages to end up in NixOS system closure that aren't actually
used. It's silly to download new versions of them at every system update.

I also have a bunch of packages in my configuration that I use rarely. For
example, I might fire up [darktable][dt] only a few times a year, but I end up
downloading it with every update. Sure, I could leave it out of my configuration
and just use `nix-shell -p`, but that's extra hassle I shouldn't have to do.

What if most packages on my system were "installed", but the data wasn't even
fetched until they were used? Of course, after it was fetched then it should be
cached locally for fast access.

### What about FUSE?

If you're familiar with the Linux filesystem space, you might be thinking we can use FUSE:
run a daemon that serves a Nix store in a smart way, doing fancy [de]compression
and fetching data on-demand.

Well, Styx is similar to that, but better:

The problem with FUSE is the performance overhead. Since each stat and read (no
writes, packages in the store are immutable) has to go to the kernel, then to
userspace, then back to the kernel, there's unavoidable latency.
(Yes, FUSE passthrough is a thing now, but it only helps if the whole file is
materialized in some filesystem, so it couldn't do extent sharing.)

What we really want for on-demand fetching is a way for the kernel to ask us
for files or parts of files, and then store that data and serve it from kernel
space in the future.

It turns out we can smash a bunch of new-ish Linux features together to achieve
all these goals at once:

### EROFS

The first part is [EROFS][erofs].
EROFS is a read-only filesystem format and driver, similar to SquashFS and
others, but much more flexible in where the "data" actually comes from.
It lets us create and mount a filesystem for a Nix package with only metadata,
without actually having any of the data locally yet.
Those data chunks can be shared across multiple of these EROFS filesystems,
providing local deduplication.

### dm-clone

The next part of the puzzle is something that bridges the gap between remote
storage and local storage: we need a system that lets us refer to data on a
remote system, that will be fetched to a local system, and cached indefinitely.
[dm-clone][dmclone] gives us what we need: it's a device mapper driver that copies a remote
read-only block device to a local one, chunk by chunk, and remembers what it's
copied, so that future reads go to the local device. We tell EROFS that all our
file data is on one of these devices.

Currently the "local" side of the dm-clone is a loopback file on a local
filesystem, but it could be configured to be a raw block device for better
performance.

### virtual block device

dm-clone needs a "remote block device" to copy from. But for differential
compression, we don't want just a dumb device, we want to run code to define the
contents of the device. That is, we need to hook in our code to the "read" path
of a block device. The way to do this is a virtual block device. Linux provides
a few methods: ublk (newer and higher performance, local only), and [nbd][nbd]
(older and slower, can run over a network). Currently Styx uses nbd, but
switching to ublk may be possible in the future.

Note that the virtual block device is only used as the "source" for dm-clone, so
it's in the uncached read path, but not the cached read path.

## Overall design

Let's get the big complex diagram out there for reference:

```mermaid
flowchart BT
    subgraph localmachine[Local machine]
        subgraph kernel[Kernel]
            erofs
            dmclone[dm-clone]
            nbd
            loopback
            filesystem[(filesystem)]
        end
        subgraph sd[Styx daemon]
            styxdaemon[Styx daemon]
            boltdb[BoltDB]
        end
        userspace([userspace programs])
        subgraph Nix daemon
            nixdaemon[Nix local store]
        end
    end

    subgraph cloud[Cloud]
        nixcache((&nbsp; Nix binary cache &nbsp;))
        subgraph ssc[Styx server components]
            subgraph lambda[AWS lambda]
                manifester[Manifester]
                chunkdiffer[Chunk differ]
            end
            subgraph s3[AWS S3]
                chunkstore[(Chunk store)]
                manifestcache[(Manifest cache)]
            end
        end
    end

    manifester-- gets nar from -->nixcache
    manifester-- writes cached manifest -->manifestcache
    manifester-- writes chunks -->chunkstore
    chunkdiffer-- reads data -->chunkstore
    erofs-- reads data -->dmclone
    erofs-- reads metadata -->loopback
    dmclone-- uncached reads -->nbd
    dmclone-- cached reads -->loopback
    loopback-- reads -->filesystem
    nbd-- served by -->styxdaemon
    styxdaemon-- writes fetched data -->dmclone
    userspace-- reads+stats files -->erofs
    userspace-- realizes store path -->nixdaemon
    nixdaemon-- requests mount of store path -->styxdaemon
    styxdaemon-- requests new manifest -->manifester
    styxdaemon-- requests diff -->chunkdiffer
    styxdaemon-- reads single chunks ----->chunkstore
    styxdaemon-- gets manifest ----->manifestcache
    nixdaemon-- gets narinfo -->nixcache
    styxdaemon-- stores metadata in -->boltdb
    boltdb-- stores data in -->filesystem
    styxdaemon-- mounts -->erofs

    style nixcache stroke-width:6px
```

Then a few definitions:

**Block**: EROFS filesystems have a block size, like all filesystems. Styx uses
4KiB blocks.

**Chunk**: To reduce metadata overhead, the unit of data sharing and data
movement is larger than a single block. The chunk size is adaptive on a per-file
basis depending on the file size, and is currently either 64 KiB, 256 KiB, or 1
MiB (16, 64, or 256 blocks). Any individual chunk may be smaller than it's
nominal size.

**Region**: dm-clone maintains presence metadata at the scale of regions.
Currently we have a 1:1 mapping from block size to region (i.e. 4KiB regions),
but this will change soon to allow larger regions and thus reduce metadata
overhead.

**Chunk digest**: Chunks are identified by a cryptographic digest. Currently
Styx uses use a 192-bit prefix of SHA-256.

**Manifest**: The goal is that we don't want to download a full nar file (which
has metadata and file data), but we do need all the metadata to create an erofs
image. So we need a thing that has just the metadata from the nar file. But, it
also needs *digests* of the data, actually the individual chunks of the data, so that we
can figure out the sharing structure. We call this a "manifest". It's similar to
a nar "listing" (supported by some binary caches), but with two addtions: For tiny
files and symlinks, we do include the data inline. For larger files, we break
them into chunks and include the digest of each chunk.

**EROFS image**: Styx constructs one EROFS image per store path. The image has
only metadata and small inline file data. The actual data is pointers to slab
devices.

**Clone slab**: A clone slab is a block device that contains all the chunks that
we know about, concatenated together (padded to the block size), implemented
with a combination of dm-clone, nbd, and loopback. A clone slab has a fixed
virtual size of 1 TiB and we can have many slabs. Currently the ultimate backing
store for a slab is a loopback device backed by a sparse file on an existing
filesystem, which means that actual space is allocated on-demand.

**Manifest slab**: Large manifests themselves are broken into chunks. These
chunks are fetched ahead of time, so they don't need the on-demand features of
clone slabs. They go in a manifest slab, which is a simple sparse file, no block
device stuff going on.

**Image slab**: EROFS requires images to be block devices also, when using a
block device for chunked data. We put our images in a single file and expose it
as a block device with loopback and dm-linear. Unlike the other slabs, this one
isn't divided into chunks (think of each image as a separate chunk).

**Styx daemon**: This runs in your local machine, next to the Nix daemon.

**Chunk store**: An object store with one object per chunk. Currently
implemented on S3 or a local filesystem.

**Manifest cache**: An object store with one object per constructed manifest.

**Manifester**: Server that can convert nar files into manifests, storing chunks
of data in a chunk store.

**Chunk differ**: Server that can compute binary diffs between arbitrary
sequences of chunks on demand.


Now we can describe the pieces and flow:

For requesting a new store path, it goes something like this:

1. A user asks the Nix daemon to realize a store path.
1. The Nix daemon queries a binary cache to see if it can substitute (requests narinfo).
1. If if finds it, and if configured, it asks Styx to substitute it instead of
   downloading the nar file.
1. Styx checks if it has an EROFS image already built. If not:
1. It checks the manifest cache to see if it can just download one. If not:
1. It asks the manifester to create a manifest for the nar.
    1. The manifester gets the narinfo and nar file.
    1. It breaks the data into chunks and stores them in the chunk store.
    1. It stores the completed manifest in the manifest cache for future requests.
    1. It returns the manifest to the Styx daemon.
1. Now the Styx daemon has a manifest. It creates an EROFS image from the
   manifest and writes it to the image slab.
1. It creates a block device for that image using loopback and dm-linear.
1. It asks the kernel to mount that EROFS image on the destination store path.
1. The kernel complets the mount operation. The store path is now mounted in the
   filesystem and can be stat'ed and readdir'ed with no additional interaction
   from Styx or Nix.
1. Styx reports success to Nix.
1. Nix records that the store path has been successfully substituted.

That's the simple case. Complications that might happen:

- The manifest might be "chunked" itself. We do this when it's too big and could
  benefit from differential compression. In this case, we have to get the chunks
  of the manifest to reassemble it before we can build the image. This basically
  follows the read path below.
- The image might be very large and we need to break up the manifesting
  operation into shards. Currently this is driven by the client side, though it
  should move to the server for consistency.

Now suppose a userspace program does a read from a file. That looks like this:

1. Userspace calls read on a file in a Styx EROFS mount.
1. The EROFS filesystem that we constructed tells EROFS that the chunk at that
   offset is actually found at a particular offset in a different "device",
   which is actually our clone slab.
1. dm-clone consults its metadata to check if the data at that offset is
   "hydrated" (present locally).
1. If so, it reads the data from the "destination", i.e. a loopback block device
   pointing at a local file. Note the chunks are shared across images, so the
   data may have been hydrated by another image.
1. If not, it does a read on the "source", i.e. an nbd device. The server is the
   Styx daemon.
1. Styx gets the nbd read request and figures out what chunks are at that
   offset/length.
1. Now there are a few options for how it can get the data for the chunks:
    1. It can request a single chunk from the chunk store.
    1. It can guess that some nearby chunks of the same file/image are also
       going to be requested, and ask the chunk differ to recompress and send a
       batch of chunks at once. This is higher latency (the server side is doing
       more work), but will generally give better compression than individual
       chunks.
    1. It can guess that the requested chunk and some nearby chunks are likely to
       be similar to a run of chunks that it already has. E.g. a bunch of chunks
       for a newer version of a package are similar to the corresponding chunks
       from the previous version of the same package. It can ask the chunk differ
       for a binary diff, which can provide much better compression.
1. Once it has the data, it writes to the dm-clone device. This marks it as
   "hydrated" so that future reads will not go through nbd. It also returns the
   data as the result of the nbd read. This unblocks the userspace process that
   did the read.



## Discussion and notes

### Security

Nix's security for binary substitution is based on the nar hash: a cryptographic
digest of the whole nar file. Since our goal is to avoid downloading nar files,
we can't verify a nar hash at substitution time. (We can verify it if all data
for a package is completely fetched, but that might never happen for some
packages.)

Instead, the manifester verifies the nar hash, and then signs the manifest with
its own key. The Styx daemon verifies the manifest signature. This obviously
means that **the end user needs to trust the manifester**, in addition to the
nar signer as usual. This is sort of unfortunate but it's the best we can do
without changing Nix itself. With tighter intergration to Nix and a different
binary cache substitution protocol, we could of course do better here.

Note that we don't have to trust the chunk store, manifest cache, or chunk
differ: chunks are content-addressed so can be verified independently.


### Chunking schemes

EROFS basically imposes a chunking scheme on us: aligned chunks of some fixed
power-of-two multiple of the block size, sequentially from the start of each
file.

(Note that EROFS supports more flexible chunking when using its compression
features. As far as I can tell, you can't use both compression and cross-image
sharing at once. Maybe that'll be possible in the future.)

How does this compare to content-defined chunking (CDC)? CDC can theoretically
share more data, especially if you use a smaller chunk size. But chunks at
non-aligned offsets add more overhead to reconstructing files. Of course you can
transfer data with CDC and reconstruct it into a filesystem. But then you lose
the benefits of CDC in the local filesystem.

The idea of Styx is to partially decouple local storage sharing from network
transfer sharing. Local storage uses aligned fixed size chunks for performance
(this part isn't really changeable), but as long as we can reconstruct the data,
we can inject anything into Styx: whole nar files, CDC-reconstituted nars,
differentially-compressed nars, or (the current implementation)
differentially-compressed/individually-retrieved chunks.

There are some nice properties of using the same chunks for transfer that we do
for storage, notably it reduces the metadata overhead of keeping track of what
we have and what we're missing, and makes building manifests simpler. But it's
not strictly required.

One additional benefit of aligned fixed-size chunking is that we can support
materializing data on regular filesystems using the same chunks, without using
any extra disk space: if you wanted to have a local CDC content-addressed chunk
store, but also a usable Nix store, you'd have to duplicate all your data. With
aligned fixed-sized chunks plus a filesystem that supports extent sharing, like
btrfs or XFS, the materialized store can share the same underlying blocks as the
slab file, using no extra space. See "Materialize" and "Vaporize" below.


### Diffing compressed files

If you've poked around in your Nix store, you might have noticed some packages
contain compressed files. Prominent examples are man pages (compressed with
gzip), Linux kernel module files (compressed with xz), and Linux firmware
(compressed with xz). This makes some sense for normal substitution, since those
files aren't often used and can be smaller on disk.

For Styx, though, this is actually counterproductive: Files that are not used are
simply never downloaded, so it doesn't matter whether they're compressed or not.
Per-file compression also interferes with Styx's differential compression (and
nar compression too for that matter): A small change in a file will produce a
large change in the compressed version of that file, at least after the first
point where they differ.

Can we still get some benefits of differential compression? Yes, we just have to
do it on the uncompressed data: To construct a diff, we decompress a whole
target file and a whole base file, and diff those. The tricky part is that when
we reconstruct the target, we get it in uncompressed form, but we need the
compressed form. So we have to recompress it. In general, this may not be
possible: compression algorithms may not be deterministic, and even if they are,
they may have many parameters that affect the output and we may not know the
exact parameters used the first time.

It turns out that in the most common cases, it is possible:

- Man pages are compressed with gzip with default settings (level 6), and gzip
  is very stable.
- Linux kernel modules are compressed with xz with non-standard but known
  settings, which are deterministic and seem stable from version to version.


### Prefetch

Sometimes you know that you're going to need to download almost all the data in
a package and want to just ensure it's there, instead of fetching it on-demand.
Essentially, you just want the differential compression features of Styx without
the on-demand. After a package has been installed by Styx as an EROFS mount, do:

```sh
styx prefetch /nix/store/...-mypackage/
```

This is slightly more efficient than just reading all the files (it uses
different parameters for fetching).

### Materialize

Sometimes you might want only differential compression and not on-demand
fetching, but furthermore you need the files to be present on a "real"
filesystem, e.g. because you're using Styx to download your kernel or firmware
or something that has to be present in early boot.

For that case there's `materialize`: This is similar to mounting a package as
EROFS and then copying into a plain filesystem, but more efficient:

1. If you're using a filesystem with extent sharing like btrfs and materializing
   on the root fs, the destination will share extents with the Styx slab backing file,
meaning it will use no extra space.
2. If you're using a filesystem without extent sharing, the copy will still be
   done with `copy_file_range`, which is a little more efficient.

Downloading the data is done with the same parameters as prefetch.

You can tell Nix to use Styx to materialize packages using the
`styx-materialize` setting.

If you want to use materialize only and not any of the on-demand features, run
the styx daemon with `--non-on-demand`. In that mode, it won't require any
unusual kernel modules. The on-demand mode is permanent setting, it can't be
switched after initializing the cache (yet).

### Vaporize

The opposite of "materialize" is "vaporize": this copies data from a local
filesystem into the Styx slab file (on btrfs it will attempt to share extents
where possible).

Why would you want to do this? When transitioning a system to use Styx for more
packages, it would be nice to be able to share space with existing packages
where possible. This lets you do that: you can vaporize all or most of your Nix
store (without consuming much extra disk space), then install (either mount or
materialize) new packages with Styx avoid downloading some data that you already
have.

Note that you can't diff from these chunks, initially, because they may not
exist on the remote chunk store. After mounting/materializing at least one
package that refers to the same chunks, they'll be available for diffing through
that package.

In some sense, vaporize + materialize is a fancy de-duplication mechanism for
btrfs and similar filesystems, that also integrates with Styx' on-demand and
compression features.

```sh
nix-store -qR /run/current-system |
  xargs stat -f -c '%n %T' | grep -v erofs | cut -d ' ' -f 1 |
  xargs -n 1 styx vaporize
```

Note that vaporize is not optimized and is pretty slow right now, but you only
have to do it once.


### GC

So far we've only written data. How do we clean things up? There's enough
metadata in the db to trace all chunk references, so we can find unused chunks.
We can then use either block discard (for clone slabs) or fallocate (for
manifest/image slabs) to free space in the slab file.

```sh
# basic stats:
styx gc | jq
# more stats on data freed:
styx gc --with_freed_stats | jq
# nothing actually happens until you use --doit
styx gc --doit
# you may need to include this to handle images that weren't fully mounted:
styx gc --error_states --doit
```

*This is only lightly tested.*


### CI

There's a CI system (named Charon, on theme) that builds a basic NixOS
configuration with the custom kernel options and patched Nix, and pushes it to a
binary cache on S3.
It re-builds on any update to either the NixOS channel or to the Styx release
branch.

It also builds Styx manifests and pushes all the required chunks into the chunk
store, so that requests can be satisfied quickly from the manifest cache.


### Cost of server components

For one or a few users, the Styx instance on AWS fits easily in the Lambda free
tier, and S3 storage is only a few dollars per month. Some basic simulation and
price modeling suggests that each user might cost somewhere in the $0.10-$1.00
range per month. That's mostly egress and a little bit on compute (typical for
public cloud). Overall, it's unlikely to be economical in a setting like the
public binary cache.

In a private setting though, e.g. a CI cluster or deployment environment, where
egress isn't a factor and the compute can run on EC2 or even bare metal, a local
chunk store, manifester, and differ may make a lot of sense.


## How to use it

There's a NixOS module to set up the Styx daemon and dependencies.

There's an easy interactive VM to play with it quickly, or you can import the
module in your NixOS configuration.

Styx currently requires a patched Nix binary. Patches are currently available
for Nix 2.18, 2.24, 2.28, and 2.34. (Ask if you need another version.) By
default, 2.34 will be used.

You can use the Styx binary cache to get the patched Nix without rebuilding. Set
`services.styx.enableStyxNixCache = true;` to enable it and trust its signing
key. The rest of Styx is in Go and builds pretty quickly.

### With flakes

There's a flake if you use flakes.


#### Start an interactive VM

*This VM uses services in my AWS account. I may turn them off or break them at
any time.*

```sh
# from a checkout:
nix run .#vm

# from anywhere:
nix run github:dnr/styx/release#vm

# use other root filesystems:
nix run .#vm-btrfs
nix run .#vm-xfs
```

The VM logs in as root on the console and initializes Styx automatically.
The Styx binary cache is enabled.
It shares a pinned nixpkgs on `/tmp/nixpkgs`, sets `NIX_PATH`, and shares the
Styx source on `/tmp/styxsrc`. Styx substitutes all packages ≥ 32KiB; try
`nix-shell -p ...`. Shut down with `poweroff`.

By default this keeps the disk in a file in the current directory (`styx-vm-ext4.qcow2`).
Remove it start again, or set `NIX_DISK_IMAGE` to choose another location.
The VMs are set to use 4 GiB of RAM so Nix evaluation doesn't run out of memory.


#### Run the test suite in a VM

From a checkout, run the ext4, btrfs, and XFS suites with `nix flake check -L`,
or select one (replace `x86_64-linux` with `aarch64-linux` on ARM):

```sh
nix build -L .#checks.x86_64-linux.ext4
nix build -L .#checks.x86_64-linux.btrfs
nix build -L .#checks.x86_64-linux.xfs
```


#### Use it in your system configuration

*This stuff is still experimental, be careful.*

Add Styx to your system flake and import its NixOS module:

```nix
{
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
    styx.url = "github:dnr/styx/release";
    styx.inputs.nixpkgs.follows = "nixpkgs";
  };

  outputs = { nixpkgs, styx, ... }: {
    nixosConfigurations.mymachine = nixpkgs.lib.nixosSystem {
      modules = [
        styx.nixosModules.default

        ({ pkgs, ... }: {
          # enables the daemon, patched nix, and nix settings:
          services.styx.enable = true;

          # package-name regexes for on-demand fetching. exclude anything
          # needed to boot the system or connect to the network.
          nix.settings.styx-ondemand = [ "list" "of" "package" "name" "regexps-.*" ];

          # any package can safely use materialize:
          nix.settings.styx-materialize = [ ".*" ];
        })
      ];
    };
  };
}
```

See [module/default.nix](module/default.nix) for other options options.

After rebuilding and activating, initialize the daemon to point it to the Styx
services in my AWS account:

```sh
StyxInitTest1

# that's just a script containing:
# styx init --params=https://styx-1.s3.amazonaws.com/params/test-1 --styx_pubkey=styx-test-1:bmMrKgN5yF3dGgOI67TZSfLts5IQHwdrOCZ7XHcaN+w=
```

*This initializes Styx using services in my AWS account. I may turn them off or
break them at any time.*


### Without flakes

Styx local development uses Styx's custom pinning tool called `spin`. By default,
its pins use `builtins.fetchTarball`, so a local Styx daemon is not needed to
fetch them. To use Styx substitution when a daemon is available, set:

```sh
export USE_SPIN=1
```

#### Start an interactive VM

```sh
./bin/runvm
```

#### Run the test suite in a VM

```sh
./bin/testvm
```

#### Use it in your system configuration

Use the pinning tool of your choice to get the Styx source, then import the
NixOS module in the `module` directory into your configuration.

E.g. with plain `fetchTarball`, something like:

```nix
imports = [
  "${builtins.fetchTarball "https://github.com/dnr/styx/archive/release.tar.gz"}/module"
];
services.styx.enable = true;
nix.settings.styx-ondemand = [ "list" "of" "package" "name" "regexp-.*" ];
nix.settings.styx-materialize = [ ".*" ];
```

And then after activation, run:

```sh
StyxInitTest1
```

### nix-gocacheprog

Styx enables [nix-gocacheprog][ngcp] to allow local development to use the Go
cache (impurely but conveniently):

```sh
export USE_NIX_GOCACHEPROG=1

nix-build -A styx-local
./bin/testvm
./bin/runvm
```

### Set up server-side components

This isn't well-documented yet, but see the Terraform in the `tf` directory and
modify it for your needs.


## Roadmap and future work

### Realistic

- Improve chunk diff selection algorithm. The current algorithm is a very crude
  heuristic. There's a lot of potential work here.
    - Improving base selection
        - Getting a 'system" for each package and only using same system as base
        - Using multiple bases
    - Exploring other approaches like simhash
    - Consider how to make diffs more cacheable
- Combine multiple store paths into images to reduce overhead
- Run a system with everything not needed by stage1+stage2 on Styx
- Closer integration into other binary caches and maybe Nix itself


### Slightly crazy

- Boot a system with almost everything in the store in Styx (kernel + initrd
  copied to /boot, Styx started in stage1)


# AI & LLM Usage

tl;dr: mostly hand-written and designed, minimal usage for coding, some usage
for debugging and testing.

Detail: The first version of Styx (using EROFS fscache) was written in 2024,
long before LLMs could help for a project like this. Most of the core hasn't
changed much, except replacing fscache with dm-clone + nbd in 2026.

I try to be sparing with LLM coding: There's very little in the core of the system.
I've used LLM output for unit tests, scripting, and some uninteresting pieces around the edges.
I've also used LLMs and agents for Linux reference, tracking down tricky bugs, design conversations, and code review.
It should go without saying, all LLM output is thoroughly reviewed, and often rewritten.


[nxdch]: https://github.com/dnr/nix-sandwich/
[dt]: https://search.nixos.org/packages?show=darktable
[erofs]: https://erofs.docs.kernel.org/
[dmclone]: https://docs.kernel.org/admin-guide/device-mapper/dm-clone.html
[nbd]: https://en.wikipedia.org/wiki/Network_block_device
[ngcp]: https://github.com/dnr/nix-gocacheprog/


# License

MPL-2.0

**Exceptions:**

All the code under `forked` inherits its original licenses.
