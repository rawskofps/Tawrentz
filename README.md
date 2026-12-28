# Welcome to Tawrentz 👋

Tawrentz is a simple, good-looking torrent app for Mac and Windows. It's free, with no ads and no account to sign up for.

Add a magnet link, watch it arrive, and start watching your video before it's finished. Check on things from your phone, play films on your TV, and see your downloads cross the world on a live map.

### [⬇️ Download the latest version](https://github.com/rawskofps/Tawrentz/releases/latest)

Choose the file ending in **.dmg** for Mac, or **.exe** for Windows.

![The Home page, with speeds, a small live map and lists of torrents](site/shots/site_home.png)

## Install it

**Mac** (macOS 13 or later, Apple or Intel)
1. Open the .dmg file and drag Tawrentz into Applications.
2. Open Tawrentz.
3. If your Mac blocks it, go to **System Settings → Privacy & Security**, scroll down and click **Open Anyway**.

**Windows** (Windows 10 or 11)
1. Open the .exe file.
2. If you see "Windows protected your PC", click **More info**, then **Run anyway**.
3. Tawrentz installs and opens by itself.

The warnings appear because Apple and Microsoft charge developers to have their apps recognised, and I haven't paid for that. Only download Tawrentz from this page.

## What it can do

**Downloading**
- Open magnet links with one click, or drop in a .torrent file
- Choose which files you want
- Watch a video while it's still downloading
- Drag your list into order, and see how long everything will take
- Set speed limits, or slow down at certain times
- See a warning before your disk fills up

**Sharing**
- Keep sharing after a download finishes, with a goal for when to stop
- See which torrents need you most
- Make your own torrents
- VPN-only mode, which pauses everything if your VPN goes off

**The world map**
- Watch data move between you and other countries, live
- Switch to a globe and spin it
- Light up countries as you share with them, and earn badges
- Follow one torrent's journey
- See how many people have Tawrentz open, and where

**TV and phone**
- Play on Chromecast and smart TVs that support DLNA
- Scan a code to use your phone as a remote, with no app to install

**Making it yours**
- List, compact list or cards
- Seven sets of colours, including Neon
- Lots of sounds for when a download finishes
- Stats, records and a year in review

![A globe in neon colours, with lines to the countries you're sharing with](site/shots/site_globe.png)

![Torrents shown as cards](site/shots/site_main.png)

*Pictures use example data.*

## Privacy

**What the app sends**
- A random code that changes each time you open the app, to count how many people are online. The counter also notes your country, and whether it's your first time that day or week. You can turn this off in Settings.
- Your state or region, such as Florida or Scotland, only if you choose to show it. Never your town.
- The amount you've uploaded, only if you choose to add it to the total for everyone.
- A check to GitHub for new versions, and a download of a public list that matches addresses to countries.

**What it never sends**
- Your name or email. It never asks for them.
- What you download, share or watch.
- The addresses of people you connect to.

Torrents aren't private by nature. As with any torrent app, other people sharing the same torrent can see your IP address. **Tawrentz is not a VPN.**

## Common questions

**It says others may not be able to reach me. Is that bad?**
Your downloads still work, but you'll share with fewer people. Turning on UPnP in your router's settings usually fixes it.

**Will it play on my TV?**
Your TV and computer need to be on the same network. TVs differ in what they can play, so try an MP4 first.

**Does it work on iPhone or Android?**
Only as a remote for the app on your computer.

**What can I download with it?**
Anything you have the right to. Lots of free software and films are shared this way, including Linux, LibreOffice and the Blender open movies. Please respect the people who make things.

## Help and support

- **Something not working?** [Report a problem](https://github.com/rawskofps/Tawrentz/issues). Say whether you're on Mac or Windows, and which version you have.
- **Like it?** [Buy me a coffee on Ko-fi](https://ko-fi.com/rawskofps), or tell a friend.

---

## For developers

The engine is written in Go using only its standard library. The interface is one HTML page, shown in a small native window on Mac and in Edge on Windows.

| Folder | What's inside |
|---|---|
| `engine` | The torrent engine, and its tests |
| `engine/ui` | The interface, the phone remote and the map data |
| `shell` | The Mac window, menus and notifications (Objective-C) |
| `stubs` | What the Mac build needs to link without Apple's SDK |
| `sounds` | The code that makes the completion sounds |
| `counter` | The online counter and users map (a Cloudflare Worker with a D1 database called `DB`) |
| `tools` | Builds the map data, signs the Mac app and makes the .dmg |
| `site` | The website |

**Building it.** Both apps are built on Linux. You need Go 1.27, Python 3, Node.js, and clang, lld and llvm 18. The Windows build and the website also need Pillow, and the website needs fontTools and the Fira Sans font.

```sh
python3 build.py       # makes Tawrentz-<version>.dmg
python3 build_win.py   # makes Tawrentz-<version>.exe
cd engine && go test . # runs the tests
```

The version number is `appVersion` in `engine/engine.go`.

If you make your own version, change `onlineURL` in `engine/online.go`, `updateRepo` in `engine/update.go` and `supportURL` in `engine/support.go` so they point to your own.

## Thanks to

- [Natural Earth](https://www.naturalearthdata.com) for the map (public domain)
- [ip-location-db](https://github.com/sapics/ip-location-db) for matching addresses to countries (PDDL)
- The [time zone database](https://www.iana.org/time-zones) for where countries are (public domain)
- [Noto Emoji](https://github.com/googlefonts/noto-emoji) for the flags on Windows
- [Fira Sans](https://github.com/mozilla/Fira) for the website's lettering (SIL Open Font License)

© 2026 RawskoFPS. Please ask before reusing the code.
