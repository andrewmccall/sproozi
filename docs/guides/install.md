# Install the CLI

Install `sproozi` on the machine where you control agent work. Agent sandboxes
run in Linux containers. Installing the CLI does not start a service or create
credentials.

## Homebrew

On macOS or Linux:

```sh
brew install andrewmccall/tap/sproozi
sproozi --version
```

Homebrew installs a prebuilt bottle on Apple silicon macOS and on Linux (ARM64
and x86-64); Go is not needed to run Sproozi. Intel macOS has no bottle, because
Homebrew supports it only at Tier 3 and ships no Go bottle for it. There,
Homebrew compiles Go and Sproozi, so the `darwin_amd64` [release
archive](#download-a-binary) is usually the easier choice.

The formula also installs the release source in `$(brew --prefix)/share/sproozi`,
which [`sproozi images build`](../reference/local-installation.md#build-container-images-explicitly)
uses without downloading it.

To compile the CLI yourself instead:

```sh
brew install --build-from-source andrewmccall/tap/sproozi
```

A source installation needs Go, which Homebrew supplies as a build dependency.
Platforms without a compatible bottle also build from source. To update, follow
[Upgrade](#upgrade).

## Download a binary

Open the [latest release](https://github.com/andrewmccall/sproozi/releases/latest).
Choose the archive for your system:

| System | Architecture | Archive suffix |
| --- | --- | --- |
| macOS | Apple Silicon | `darwin_arm64.tar.gz` |
| macOS | Intel | `darwin_amd64.tar.gz` |
| Linux | x86-64 | `linux_amd64.tar.gz` |
| Linux | ARM64 | `linux_arm64.tar.gz` |
| Windows | x86-64 | `windows_amd64.zip` |

Download `checksums.txt` from the same release. Compare your archive's SHA-256
with its entry before extracting it. On macOS use `shasum -a 256 FILE`; on Linux
use `sha256sum FILE`. In PowerShell use:

```powershell
Get-FileHash .\sproozi_VERSION_windows_amd64.zip -Algorithm SHA256
Expand-Archive .\sproozi_VERSION_windows_amd64.zip -DestinationPath .\sproozi
.\sproozi\sproozi.exe --version
```

Replace `VERSION` with the release number. Put the extracted executable in a
directory on your `PATH`. Standalone binaries are unsigned. `checksums.txt` comes from the same
release, so it catches a damaged download, not a tampered release. Homebrew is the
recommended macOS installation path.

## Upgrade

Upgrading the CLI replaces only the `sproozi` program. An installation made by
`sproozi init` keeps two things from the earlier release until you change them:
its agent image, which holds the coding agents and the programs that run them
in the container, and the background service, if it is running.

1. Finish with your sessions. `sproozi ls` lists them. A session stopped on this
   machine, or not finished, keeps the agent image, because its conversation was
   written by the agent in it. Save what you need, then delete each one with
   `sproozi rm ID`, which deletes its saved work. End an unfinished one with
   `sproozi cancel ID`. A cancelled session, and one stopped in a cluster, can
   stay.
2. Stop the service and upgrade the CLI:

   ```sh
   sproozi service stop
   brew update
   brew upgrade sproozi
   ```

   If you downloaded the binary, replace it with the new release's instead.
3. Change the agent image to the new release's, then check the installation:

   ```sh
   sproozi images prepare
   sproozi service start
   sproozi doctor
   ```

`sproozi service start` runs the service from the new release. If you left the
earlier one running, `sproozi images prepare` restarts it only when it changes
the image.

To upgrade without giving up your sessions, skip the first step. The new CLI
keeps running them, and new ones, in the earlier image. `sproozi images prepare`
then changes nothing: it names the sessions that keep the image and the command
that frees it from each. Until you change the image, a session can lose its work
since the last save when you quit the agent or it crashes, at its deadline in the
middle of a turn, or when it is too large to save. It also loses edits when you
stop or move it before its agent has finished a first turn, so let the agent
finish one before you do either. `status` then says so. `sproozi run` and
`sproozi resume` remind you that the release has another image. A session that
you pull from an updated cluster may not resume here before you change it; the
message then says so, and its work is kept.

An image you chose with `--image` or `--build` is yours to change: `sproozi run`
does not mention the release's, and `sproozi images prepare` without options
replaces yours with it. The
[reference](../reference/local-installation.md#change-the-agent-image) has the
exact rules.

## Choose the next step

The CLI runs sessions on this machine through a background service, and in
Kubernetes through a cluster executor. These guides use it:

- [Local sessions](local-sessions.md) runs Codex, Claude Code or Copilot in local Docker
  after `sproozi init`. It needs no cluster and no checkout.
- [Move a live session between Docker and Kubernetes](session-mobility.md)
  configures the service by hand and starts a session in local Docker.
- [Run a task in a cluster, then resume it locally](portable-workflows.md) runs Codex in
  Kubernetes and continues its work locally.
- [Hermes with cluster work](retained-work-kubernetes.md) connects a persistent
  Hermes assistant to that cluster work.
- On Windows, read [Use Sproozi on Windows](windows.md) before configuring the
  service.

`sproozi init` pulls the release's agent image and prepares the
network, certificates and credentials. To build the native and control images
yourself instead, `sproozi images build` uses the release source without a
checkout. The other guides build images and the cluster executor from a checkout
of this repository. Use the checkout of the
same release as your CLI: `sproozi --version` prints the version, and its tag
is that version with a `v` prefix, for example `git checkout v0.2.2`. The CLI
archive does not contain sandbox images.

The Kubernetes guides don't use the CLI. [Install on Kubernetes](install-kubernetes.md)
uses the release's Kubernetes assets, which reference the same published
images.

## Build from source

With Go and Git installed, run this command in the repository:

```sh
go build -o bin/sproozi ./cmd/sproozi
```

On Windows use `-o bin/sproozi.exe`. Source builds report `dev` unless you set
release metadata with linker flags.
