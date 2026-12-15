# Security

## Reporting a vulnerability

Do not open a public issue. Use GitHub's private reporting: in the repository's
[Security](https://github.com/Kei333x/sirthor/security/advisories/new) tab choose
"Report a vulnerability". The report stays visible only to you and to the maintainer.

If you can, include:

- the SirThor and Windows versions;
- the steps to reproduce the problem (a test `.torrent` file or magnet link helps);
- what an attacker gains: writing files outside the download folder, sending traffic
  outside the VPN, reading the local server's token, and so on.

SirThor is a hobby project with no guaranteed response time. Fixes land in the latest published
version: earlier versions are not updated.

## What counts as a vulnerability

- Traffic (peers, trackers, DHT, DNS, webseeds) that leaves through anything other than the chosen VPN adapter,
  or goes to the LAN or loopback when that is not allowed.
- Names or paths inside a torrent that cause writes outside the download folder.
- Access to the local server (`127.0.0.1`) from another user or from a website; API calls
  accepted without a valid token, or streams served without a valid signature.
- Network requests the user did not ask for.

Known limitations are listed in the "Security and privacy" table of the [README](README.md): for
example, the executable is not signed and there is no system-wide kill switch (WFP).
