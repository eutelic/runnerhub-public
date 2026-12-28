# RunnerHub media kit

[![RunnerHub runs GitHub Actions on your hardware](assets/runnerhub-social.png)](assets/runnerhub-social.png)

The SVGs are self-contained and respect reduced motion. Use the PNG for a still preview and the looping GIFs where animated SVGs are unsupported. The GIFs always move.

| Artwork | Files | Size | Loop |
| --- | --- | --- | --- |
| RunnerHub banner | [SVG](assets/runnerhub.svg) · [GIF](assets/runnerhub.gif) | 1200 × 600 | 10 seconds |
| Link preview | [PNG](assets/runnerhub-social.png) | 1280 × 640 | Still |
| Choosing a host | [SVG](assets/fleet-routing.svg) · [GIF](assets/fleet-routing.gif) | 960 × 480 | 12 seconds |
| Push to passed, a real run | [MP4](assets/first-job.mp4) · [GIF, 3× speed](assets/first-job.gif) | 1280 × 720 | 56 seconds |
| Dashboard tour, sample data | [GIF](assets/dashboard-tour.gif) | 1100 × 744 | 12 seconds |
| One job from queue to cleanup | [SVG](assets/job-lifecycle.svg) · [GIF](assets/job-lifecycle.gif) | 960 × 440 | 14 seconds |
| TrueNAS installation | [SVG](assets/truenas-install.svg) · [GIF](assets/truenas-install.gif) | 960 × 290 | 16 seconds |
| Homelab illustration | [WebP](assets/runnerhub-lab.webp) | 1672 × 941 | Still |
| RunnerHub mark | [Transparent PNG](assets/runnerhub-logo.png) | 96 × 96 | Still |

## Suggested alt text

- **Banner.** A fresh worker rises from a server, runs one GitHub Actions job and disappears after it passes.
- **Choosing a host.** A build moves to the fallback machine. A GPU job waits for the machine tagged `gpu` even though a different machine has room.
- **Push to passed.** After `git push`, three test jobs run side by side and a packaging job follows. All four pass and their workers are removed.
- **Dashboard tour.** The fleet overview shows three online hosts. Active runners shows a job on each host. Worker history shows all three jobs succeeded.
- **Homelab.** A NAS, a server and a workstation connect to a glowing green cube with a check mark.

## Rebuild the animations

Run these commands from the repository root with Node.js, npm and FFmpeg installed. The temporary directory keeps the rendering tools out of the checkout. The browser uses local fonts, so the exact pixels may vary across machines.

```sh
tools_dir="$(mktemp -d)"
npm install --prefix "$tools_dir" --no-audit --no-fund playwright@1.63.0
"$tools_dir/node_modules/.bin/playwright" install chromium
export NODE_PATH="$tools_dir/node_modules"
render=scripts/render-animation-gif.cjs
art=docs/assets
node "$render" "$art/runnerhub.svg" "$art/runnerhub.gif" 10 20 "$art/runnerhub-social.png"
node "$render" "$art/fleet-routing.svg" "$art/fleet-routing.gif" 12 20
node "$render" "$art/job-lifecycle.svg" "$art/job-lifecycle.gif" 14 12
node "$render" "$art/truenas-install.svg" "$art/truenas-install.gif" 16 6
node scripts/render-dashboard-tour.cjs "$art/dashboard-tour.gif"
node scripts/test-public-page.cjs
```

For the SVG renderer the two numbers are seconds and frames per second. Match the duration to one complete loop. An optional final PNG path captures the reduced-motion composition at 1280 pixels wide. Use only the project's reviewed SVGs as renderer inputs.

The dashboard recording uses the project's web interface in a fresh, offline browser. It serves fictional API responses in memory and adds captions and a pointer during capture. It needs no running instance, account or credentials. The page test checks scheduling, cleanup, navigation, artwork and reduced motion at desktop and mobile sizes.

The push-to-passed recording shows real jobs in a private test repository on one machine. The captions and timer were added during recording, the repository's name was replaced with `example/shop`, and one sign-in hint was hidden because the recorder used an API key.

The homelab illustration was generated with OpenAI's built-in image generator and encoded as WebP for the page. The diagrams are editable SVGs.
