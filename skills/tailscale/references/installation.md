# Installation

Pick the install that matches the platform: the download page <https://tailscale.com/download>, the platform app
store, or on Linux the install script (`curl -fsSL https://tailscale.com/install.sh | sh`), then `sudo tailscale up`
and open the printed login URL. The script handles Ubuntu, Debian, RHEL, CentOS, Fedora, Raspberry Pi OS, Amazon
Linux, openSUSE, Oracle Linux and VMware Photon OS.

## Linux without the script

- **Arch Linux and NixOS**: install the `tailscale` package with `pacman` or the NixOS configuration.
- **Static binaries** for unsupported distributions (the archive's `systemd/` directory has a unit file):

```bash
# Download the archive for your architecture from https://pkgs.tailscale.com/stable/
tar xvf tailscale_<version>_<architecture>.tgz
sudo tailscaled --state=tailscaled.state   # run the daemon
sudo tailscale up                          # in another shell
```

## macOS variants

| Variant | Notes |
| --- | --- |
| Mac App Store | GUI, sandboxed |
| Standalone (GUI) | <https://tailscale.com/download/mac>; same GUI, not sandboxed |
| Open-source CLI (`tailscaled`) | CLI only; the only variant that runs the Tailscale SSH server |

The GUI variants expose the CLI through the app's CLI integration setting, or directly as
`/Applications/Tailscale.app/Contents/MacOS/Tailscale <command>` ([cli.md](cli.md)).

## Windows

<https://tailscale.com/download/windows>; enterprises can deploy the MSI. WSL 2 is supported: install Tailscale on
Windows or inside the distribution, and see the Tailscale docs for which fits.

## Update and uninstall

- Update with `tailscale update` (`--dry-run` previews, `--yes` skips prompts), the app, or the app store. Auto-update
  is set per device (`tailscale set --auto-update`), in the admin console, or by MDM.
- Uninstall following the platform's own steps; on Linux `apt remove tailscale` or `yum remove tailscale`.
