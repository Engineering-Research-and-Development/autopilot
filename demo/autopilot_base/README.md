# AUTOPILOT: Packaging Line Simulator and Closed-Loop Speed Advisor

A three-container demo scenario. A Node-RED **simulator** reproduces a packaging line, a second Node-RED instance (**autopilot**) watches the line, detects quality and flow problems, proposes speed changes, and can apply them automatically. A small **ML service** predicts the robot speed that should meet a given quality target.

## Architecture

```mermaid
flowchart LR
    subgraph SIM["simulator (Node-RED, host :1881)"]
        LP["Load Package"] --> ROB["Robot"]
        LPL["Load Pallets"] --> ROB
        ROB --> CAM["Camera"] --> SW["Smartwatch"] --> LAB["Labeler"]
        LAB --> GOOD["Pick Area (good)"]
        LAB --> SCRAP["Scrap Area"]
    end

    subgraph AP["autopilot (Node-RED, host :1880)"]
        AN["Analysis Flow"] --> PL["Planning"] --> EX["Execute"]
        ST["Status + Web UI"]
    end

    ML["speed_prediction (FastAPI-style service, :8010)"]
    PUL[("Apache Pulsar (external)")]

    GOOD -- "POST /good_area" --> AN
    SCRAP -- "POST /scrap_area" --> AN
    ROB -- "POST /robot" --> AN
    LP -- "POST /package" --> AN
    LPL -- "POST /pallet" --> AN
    AN -- "POST /infer {quality}" --> ML
    EX -- "POST /robot/speed, /load/speed" --> SIM
    ST -- "GET /line" --> SIM
    SIM -- "events on 8 topics" --> PUL
```

| Service | Image | Host port | Role |
|---|---|---|---|
| `simulator` | `nodered/node-red:latest` | 1881 | Production line simulation, REST control API |
| `autopilot` | `nodered/node-red:latest` | 1880 | Quality analysis, bottleneck analysis, planning, execution, dashboard |
| `speed_prediction` | `ghcr.io/emiliocimino/autopilotmlservice:v0.1.1` | 8010 | Returns the suggested robot speed for a quality target |

All services share the Docker network `node-red-net`, so containers reach each other by service name (`http://simulator:1880`, `http://autopilot:1880`, `http://speed_prediction:8010`).

## Repository content

| File | Purpose |
|---|---|
| `docker-compose-microservices.yml` | Starts the three services |
| `Simulator_flows.json` | Flows for the `simulator` instance (tabs: Production Line, Status) |
| `Autopilot_flows.json` | Flows for the `autopilot` instance (tabs: Config, Analysis Flow, Planning, Execute, Status) |

## Quick start

1. Start the stack:
   ```bash
   docker compose -f docker-compose-microservices.yml up -d
   ```
   Node-RED data is persisted in `./simulator_data` and `./autopilot_data`.
2. Install the Pulsar palette in **both** Node-RED instances (Menu > Manage palette > Install): `@ng-galien/node-red-pulsar` version `1.2.0`.
3. Import the flows (Menu > Import) and deploy:
   - `http://localhost:1881`: import `Simulator_flows.json`
   - `http://localhost:1880`: import `Autopilot_flows.json`

   Alternatively, copy each file to `<instance>_data/flows.json` before the first start.
4. Open the dashboard at **http://localhost:1880/autopilot/ui**.

The flows initialize themselves on deploy (inject nodes with "once" enabled), so no manual start step is needed.

## Simulator

### Line layout

```
Load Package --\
                +--> Robot --> Camera --> Smartwatch --> Labeler --> Pick Area (good)
Load Pallets --/                                                 \-> Scrap Area
```

Each stage hands pieces to the next one through a queue kept in Node-RED global context (`q_load_out`, `q_pallet_out`, `q_robot_out`, `q_camera_out`, `q_watch_out`).

### Behaviour

- **Speeds** are expressed in pieces per minute and must be in the range 1 to 20. The cycle interval is `60000 / speed` ms. A speed change applies from the next cycle.
- **Defaults**: package loader 5, pallet loader 10, robot 4, max queue size 20, 500 packages available.
- **Machine states**: `producing`, `blocked` (output queue at `max_queue_size`), `starving` (missing input), `idle`. A watchdog runs every 3 s and unlocks a machine when its output queue drops below the limit.
- **Quality model**: the robot speed sets the quality of each piece with a sigmoid, from about 99% at low speed to about 90% at speed 20:

  `quality = 0.90 + 0.09 / (1 + exp(0.3 * (speed - 10)))`

  Camera, smartwatch and labeler each pass a piece with probability `quality`, so the expected good ratio is about `quality^3` (about 93% at the default robot speed of 4, about 84% at speed 10). A failure at any stage sends the piece to the scrap area.
- **Energy model**: power grows exponentially with speed: 1 to 3 kW for the loaders, 1 to 10 kW for the robot. Power and energy per cycle are included in the event attributes.
- The three inspection stages tick every 5 s and process one piece per tick (1 s fixed processing time).

### REST API (simulator, port 1881)

| Method | Path | Body | Description |
|---|---|---|---|
| GET | `/status` | - | Summary, rates, machine states, queues, config |
| GET | `/line` | - | Snapshot for the UI: last event per machine, queues, conveyor contents |
| POST | `/config` | `{load_speed, pallet_speed, robot_speed, max_queue_size, ready_packages, pulsar_url}` | Update configuration (all fields optional) |
| POST | `/robot/speed` | `{"speed": n}` | Set robot speed (1 to 20) |
| POST | `/load/speed` | `{"speed": n}` | Set package loader speed |
| POST | `/pallet/speed` | `{"speed": n}` | Set pallet loader speed |
| POST | `/robot/speed/low` / `/high` | - | Presets: speed 2 (high quality) or 18 (low quality) |
| POST | `/unlock/:machine` | - | `load`, `robot`, `camera`, `watch`, `label` or `all` |
| POST | `/pallets/refill` | `{"amount": n}` | Add ready pallets (default 5) |
| POST | `/packages/refill` | `{"amount": n}` | Add packages (default 200) |
| POST | `/reset` | - | Full reset of counters, queues, locks and states |

### Outputs

- **Pulsar topics** (`persistent://public/default/<topic>`): `load-package`, `load-pallets`, `robot`, `camera`, `smartwatch`, `labeler`, `pick-area`, `scrap-area`. Each message carries an event-log record (`case_id`, `activity`, `machine`, `ts_start`, `ts_end`, `duration_ms`, `attributes`).
- **HTTP pushes to the autopilot**: `/good_area`, `/scrap_area`, `/robot`, `/package`, `/pallet`.

## Autopilot

### Analysis Flow

Three independent analyzers produce a result `{suggestion, pass, flags, new speeds, topic}` and post it to `/planner`:

| Analyzer (`topic`) | Input | Logic |
|---|---|---|
| **Batch QC** | `/good_area`, `/scrap_area` | Sliding window of 50 packages. If the good ratio is below the threshold, suggest the ML speed |
| **Production QC** | `/good_area`, `/scrap_area` | Cumulative good ratio, evaluated after more than 100 packages |
| **Block Analysis** | `/robot`, `/package`, `/pallet` | 16-case rule table on the status of robot, package loader and pallet loader (starving, blocked, producing). Proposes new robot and loader speeds. The pallet loader is treated as not controllable and only generates advice (for example, "put forklifts in eco mode") |

The quality threshold defaults to **0.85**. On deploy and on every threshold change, the flow calls the ML service (`POST http://speed_prediction:8010/infer` with `{"quality": <threshold>}`) and stores the returned `speed` as the speed suggested by the quality analyzers.

Analysis endpoints:

| Method | Path | Description |
|---|---|---|
| GET / POST | `/threshold` | Read or set the quality threshold (`{"threshold": 0..1}`) |
| POST | `/analysis/package/reset` | Reset the package counters of the analysis |

### Planning

`POST /planner` keeps the latest result of each analyzer and resolves conflicts with a fixed priority: **Production QC > Batch QC > Block Analysis**. For each machine (robot, package loader, pallet loader) the first actionable decision wins. The outcome (`status: ok | not ok`, and per machine `mode: increase | decrease | ok`, `reason`, `speed`) is forwarded to `/execute`.

### Execute

- `POST /execute` receives the plan and ignores it if identical to the previous one.
- **Autopilot OFF** (default): the plan is exposed as human-readable advice via `GET /suggestions` (shown in the dashboard log).
- **Autopilot ON**: the plan is applied through `POST /robot/speed` and `POST /load/speed` on the simulator.
- `GET /automate` returns the current mode, `POST /automate` toggles it.

### Dashboard

`http://localhost:1880/autopilot/ui` shows the line as a pipeline of cards (status, speed, power, queue sizes, quality checks, good and scrap counters), an activity log with the autopilot suggestions, the autopilot toggle, and manual controls for robot speed, loader speed and quality threshold. Controls are disabled while the autopilot is on. The page polls the autopilot every 0.5 to 2 s.

### ML service

`POST /infer` with `{"quality": 0.85}` returns `{"speed": <n>}`. The `image` tag is pinned in the compose file (`v0.1.1`).

## Typical demo

1. Open the dashboard and watch the line start. At default settings the line runs without major problems.
2. Raise the robot speed (for example 18) and press **SET**. Quality drops, the scrap counter grows, and after the analysis window the log shows a suggestion to lower the speed to the ML-predicted value.
3. Increase the loader speed above the robot speed to see queues fill and the robot become `blocked`, then read the Block Analysis advice.
4. Enable the **Autopilot** toggle and watch the speeds being corrected without manual input.

## Known issues and notes

Items found while reviewing the flows. Worth fixing before sharing or deploying beyond a local demo.

1. **Credentials in the flows.** Both flow files contain the Pulsar broker address and a JWT admin token in clear text. Rotate the token and move it to Node-RED credentials or environment variables before publishing the repository.
2. **Missing `/reset` on the autopilot.** The dashboard "Reset line" button posts to `/reset` and `/analysis/package/reset` on the autopilot, but only the second endpoint exists there. Add a proxy to `http://simulator:1880/reset`, as already done for `/robot/speed` and `/load/speed`.
3. **Stray line in the UI template.** `const base_url = "http://localhost:1880"` sits between `</div>` and `<script>` in the dashboard template, so it is rendered as visible text. Remove it.
4. **Random speed injector with an external host.** The simulator tab "Cycle Speeds" inject runs every 300 s and posts a random pallet speed to `http://nodered.sicuro.duckdns.org/pallet/speed`. Disable it or point it to `http://localhost:1880` for a self-contained demo. Two sibling request nodes (robot and charger) are not wired.
5. **ML dataset export is not wired.** The "Build ML Dataset" section (CSV writer to `/data/ml_dataframe.csv`) has link-in nodes without sources, so no data is collected.
6. **`/packages/refill` has no effect on the loader.** It updates a global variable, while the loader reads `ready_packages` from the `config` object. The loader also never starves on zero packages.
7. **Unused delay node.** In the Planning tab, `prepare_conflict_map` feeds a rate-limit delay node with no output.
8. **Base URL values.** The autopilot `BASE_URL` (`http://localhost:1880`) is used by the browser and by internal requests, so it must be changed together with the port mapping. The simulator sets `base_url` to `http://localhost:1881` but does not use it.
9. **Floating images.** `latest` tags for the Node-RED images make runs non-reproducible. Consider pinning a version.
