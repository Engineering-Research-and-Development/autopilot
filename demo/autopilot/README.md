# Autopilot demo: simulator → Pulsar → BaSyx → Autopilot

A simulated packaging line sends its events to Apache Pulsar. A Pulsar Function, **aas-updater**, writes every event into the machine's Asset Administration Shell (AAS) in Eclipse BaSyx. Only once BaSyx has acknowledged every write does it forward the event to **Autopilot**. Autopilot analyses the line and sends speed commands back to the simulator.

## How it works

```mermaid
%%{init: {"theme": "base", "themeVariables": {"fontFamily": "Inter, Segoe UI, Helvetica, Arial, sans-serif", "fontSize": "14px", "primaryColor": "#FFFFFF", "primaryBorderColor": "#CBD5E1", "primaryTextColor": "#0F172A", "lineColor": "#94A3B8", "edgeLabelBackground": "#FFFFFF", "clusterBkg": "#F8FAFC", "clusterBorder": "#E2E8F0", "titleColor": "#64748B"}, "flowchart": {"curve": "basis", "nodeSpacing": 40, "rankSpacing": 64, "padding": 18, "diagramPadding": 16}}}%%
flowchart LR
    subgraph canvas[" "]
        SIM("<b>Simulator</b><br/>Node-RED")

        subgraph pulsar["Apache Pulsar"]
            TOP[("<b>Event topics</b><br/>one per machine")]
            FN("<b>aas-updater</b><br/>Pulsar Function")
        end

        BSX("<b>Eclipse BaSyx</b><br/>AAS Environment")
        ERR[("<b>aas-errors</b><br/>Pulsar topic")]
        STU("<b>AAS Studio</b><br/>model editor")

        subgraph control["Autopilot"]
            AP("<b>Autopilot flows</b><br/>Node-RED")
            ML("<b>speed_prediction</b><br/>ML service")
        end
    end

    SIM -- "<b>1</b>  publish" --> TOP
    TOP --> FN
    FN -- "<b>2</b>  write values" --> BSX
    BSX -- "<b>3</b>  ack" --> FN
    FN -- "<b>4</b>  forward" --> AP
    AP <--> ML
    FN -. "on failure" .-> ERR
    AP -- "<b>5</b>  set speeds" --> SIM
    %% invisible anchor outside the canvas: keeps the canvas in the main left-to-right layout
    PAD[" "] ~~~ SIM
    BSX <-. "pull · publish edits" .-> STU

    classDef plain fill:#FFFFFF,stroke:#CBD5E1,stroke-width:1px,color:#0F172A
    classDef hero fill:#0F172A,stroke:#0F172A,stroke-width:1px,color:#FFFFFF
    classDef quiet fill:#FFFFFF,stroke:#CBD5E1,stroke-width:1px,stroke-dasharray:4 3,color:#64748B
    class SIM,TOP,BSX,AP,ML plain
    class FN hero
    class ERR,STU quiet

    %% white canvas keeps the arrows visible in dark mode; sections get a clear border
    style canvas fill:#FFFFFF,stroke:#E2E8F0,stroke-width:1px
    style PAD fill:none,stroke:none
    style pulsar fill:#F8FAFC,stroke:#94A3B8,stroke-width:1px
    style control fill:#F8FAFC,stroke:#94A3B8,stroke-width:1px

    linkStyle 0,1,2,4 stroke:#0F172A,stroke-width:1.5px
    linkStyle 3 stroke:#0F172A,stroke-width:1px,stroke-dasharray:3 3
    linkStyle 5 stroke:#94A3B8,stroke-width:1px
    linkStyle 6 stroke:#94A3B8,stroke-width:1px
    linkStyle 7 stroke:#64748B,stroke-width:1.25px
    linkStyle 9 stroke:#64748B,stroke-width:1.25px,stroke-dasharray:4 3
```

1. **Publish.** The simulator publishes one event per machine cycle on that machine's topic (`robot`, `load-package`, `load-pallets`, `camera`, `smartwatch`, `labeler`, `pick-area`, `scrap-area`).
2. **Write.** aas-updater maps the event onto the machine's `OperationalData` submodel and writes each value to BaSyx (`event.attributes.robot_speed` → `RobotSpeed`, `event.case_id` → `ProcessEventLog.CaseId`, ...).
3. **Ack.** BaSyx acknowledges each write.
4. **Forward.** Once every write is acknowledged, aas-updater posts the event to Autopilot (`/robot`, `/package`, `/pallet`, `/good_area`, `/scrap_area`). Camera, smartwatch and labeler events only go to BaSyx: Autopilot has no input for them.
5. **Set speeds.** Autopilot analyses the line, asks `speed_prediction` for a suggested speed, and sends speed commands back to the simulator.

If anything fails, the event is **not** forwarded: it goes to topic `aas-errors`, with the error and the original message.

Next to the loop, [AAS Studio](#edit-the-models-with-aas-studio) can pull a shell from BaSyx, edit it, and publish the changes back without stopping the line.

## Requirements

- Docker with Compose **2.20 or newer** (`docker compose version`)
- About 6 GB of free memory
- Free ports: 1880, 1881, 3000, 6650, 8010, 8081–8084, 8090, 9553

## Start

```bash
git clone https://github.com/Engineering-Research-and-Development/autopilot.git
cd autopilot/demo/autopilot
docker compose -f docker-compose-microservices.yml up -d --build
```

The first start takes a few minutes: it downloads the images, builds and tests the Go function, and waits for Pulsar. When it's done, every service shows `running` or `healthy`, except `pulsar-init` and `aas-updater`, which exit once their job is done:

```bash
docker compose -f docker-compose-microservices.yml ps -a
```

## Open

| What | URL | Look at |
|---|---|---|
| Autopilot dashboard | http://localhost:1880/autopilot/ui | Line status and Autopilot's suggestions |
| Autopilot flows | http://localhost:1880 | Analysis Flow: switch on `debug 6` to see `/robot` payloads arrive |
| Simulator flows | http://localhost:1881 | Production Line tab |
| BaSyx AAS UI | http://localhost:3000 | e.g. RobotComau › OperationalData, which changes every robot cycle (about 15 s) |
| Dekaf (Pulsar console) | http://localhost:8090 | Topics `robot`, ... and `aas-errors` |

## Check that data flows

```bash
# aas-updater: "running": true, numReceived going up, numUserExceptions 0
curl http://localhost:9553/admin/v3/functions/public/default/aas-updater/status

# robot values in BaSyx (keep the single quotes: $value is part of the URL)
curl 'http://localhost:8081/submodels/dXJuOmZhY3RvcnktYjpwaGFzZTM6c3VibW9kZWw6cm9ib3Q/$value'
```

## AAS models

BaSyx starts with all the models of [`Asset_Administration_Shells_models/v3_modeling`](../../Asset_Administration_Shells_models/v3_modeling) already loaded. `docker-compose-basyx.yml` mounts that folder into the AAS Environment, which loads it at startup:

| AAS | Submodel aas-updater writes | Pulsar topic |
|---|---|---|
| PackageLoader | `urn:factory-b:phase3:submodel:load-package` | `load-package` |
| PalletLoader | `urn:factory-b:phase3:submodel:pallet-loader` | `load-pallets` |
| RobotComau | `urn:factory-b:phase3:submodel:robot` | `robot` |
| BalluffCamera | `urn:factory-b:phase3:submodel:camera` | `camera` |
| Smartwatch | `urn:factory-b:phase3:submodel:smartwatch` | `smartwatch` |
| Labeler | `urn:factory-b:phase3:submodel:labeler` | `labeler` |
| PackagingLinePhase3 | `urn:factory-b:phase3:submodel:pick-area`, `...:scrap-area` | `pick-area`, `scrap-area` |

BaSyx runs in memory: a restart reloads the models and the values start empty again. After changing a model file, restart BaSyx together with its registries (restarting only `aas-env` makes it crash-loop):

```bash
docker compose -f docker-compose-microservices.yml restart aas-registry sm-registry aas-discovery aas-env
```

To keep values across restarts, give BaSyx a MongoDB: add a `mongo` service, and on `aas-env` set `BASYX_BACKEND: MongoDB` and `SPRING_MONGODB_URI`. [`v2_modeling/docker-compose.yaml`](../../Asset_Administration_Shells_models/v2_modeling/docker-compose.yaml) has a working example, including the MongoDB registries. With MongoDB, BaSyx replaces a stored submodel from a model file only when that file's `administration.revision` is higher.

Using another BaSyx? Upload the JSON files from `v3_modeling` to it, and set `basyxUrl` in `aas-updater/function-config.yaml`.

## Edit the models with AAS Studio

[AAS Studio](https://github.com/eng-identikit/aas-studio-react) is a web editor for AAS with git-like versioning. It pulls a shell from BaSyx, you edit it, and it publishes the changes back while the line keeps running. Only the submodels you changed are sent; values written by aas-updater stay live; nothing is deleted.

Set up the [frontend](https://github.com/eng-identikit/aas-studio-react) and the [API](https://github.com/eng-identikit/aas-studio-api) (with MariaDB and Redis) as their READMEs describe. For this demo:

- run the frontend with `npm run dev` on port 5173: the API only accepts that origin;
- the API calls BaSyx, so run it where `http://localhost:8081` is reachable, and add `AAS_REMOTE_ALLOWLIST=localhost` to its `.env`;
- sign in with the test account from the API's `schema/init.sql` (`admin@aas-studio.local` / `password`).

Then:

1. *Gateway* › connect to `http://localhost:8081` › import a shell, e.g. RobotComau.
2. Edit it: a value in Nameplate, a description in OperationalData, ...
3. Side menu › *Publish to server* › `http://localhost:8081`. Leave *Keep live values on the server* on.
4. In the BaSyx UI the edits are there, and OperationalData keeps changing.

Published edits last until BaSyx restarts (see [AAS models](#aas-models)).

## The aas-updater function

The Go source is in [`aas-updater/`](aas-updater). The `aas-updater` service builds it, runs the tests, registers it on the broker, then exits. Its settings are in `aas-updater/function-config.yaml`:

| Key | Meaning |
|---|---|
| `inputs` | Topics the function reads |
| `basyxUrl` | BaSyx AAS Environment to write to |
| `autopilotUrl` | Autopilot to forward to after the acks |
| `errorTopic` | Where failures go (`aas-errors`, kept 30 days / 1 GB) |
| `submodels` | Topic → submodel id to write |
| `caseIdElement` | Topics whose `case_id` is also written to an element (pallet loader: `PalletId`) |

An attribute without a matching element in the submodel is skipped. To store a new attribute, add the element to the AAS model.

After changing the code or the config, rebuild and redeploy it:

```bash
docker compose -f docker-compose-microservices.yml up -d --build aas-updater
```

Each record on `aas-errors` has a `stage` (`parse`, `mapping`, `basyx` or `autopilot`), the `errors` per element or endpoint, and the original `message`, so it can be replayed. Browse them in Dekaf.

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| Simulator logs `Producer not created`, and deploy fails | The broker was not ready when the simulator started; its Pulsar nodes only connect at start. `docker compose -f docker-compose-microservices.yml restart simulator` |
| Values don't change in BaSyx | `docker compose -f docker-compose-microservices.yml logs aas-updater` (deploy step) and the status `curl` above |
| Repo flow changes don't appear in Node-RED | The flows are copied into `simulator_data/` and `autopilot_data/` only on the first start. Delete the folder (this loses edits made in the editor) and start again |
| `port is already allocated` | Another stack uses the port: stop it, or change the left-hand port in the compose file |

## Stop

```bash
docker compose -f docker-compose-microservices.yml down       # stop, keep Pulsar data
docker compose -f docker-compose-microservices.yml down -v    # also delete Pulsar data, including the aas-errors history
```

## Files

| File | Contents |
|---|---|
| `docker-compose-microservices.yml` | Simulator, Autopilot, speed_prediction; includes the three files below |
| `docker-compose-pulsar.yml` | Pulsar (zookeeper, bookie, broker) and Dekaf |
| `docker-compose-basyx.yml` | BaSyx AAS Environment, registries, discovery, web UI |
| `docker-compose-aas-updater.yml` | Builds and registers the aas-updater function |
| `aas-updater/` | Function source, tests and config |
| `Simulator_flows.json`, `Autopilot_flows.json` | Node-RED flows, copied into the data folders on first start |
