# Integration tests

The integration tests run against a disposable single-member MongoDB replica set named `ucs-test` with test commands enabled. They create and drop their own databases and configure fail points, so never point them at a shared instance.

## Environment variables

| Variable                      | Purpose                                                                                                                                                                                    |
| ----------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `UCS_TEST_MONGO_URI`          | Connection string of the replica set, for example `mongodb://127.0.0.1:27018/?replicaSet=ucs-test`. When unset, every integration test skips and `go test ./...` runs the unit suite only. |
| `UCS_TEST_MONGO_FAILPOINTS=1` | Marks the instance as disposable and started with `enableTestCommands=1`. Without it the fail-point scenarios skip.                                                                        |

`mongotest.Connect` in `internal/mongotest` initiates the replica set by itself when it meets a server that was started with `--replSet ucs-test` but never initialized, then waits up to 30 seconds for a writable primary. Neither a local `mongod` nor a CI service container needs a separate `rs.initiate()` step.

## Docker

```sh
docker compose -f test/integration/compose.yaml up -d --wait
make test-integration
docker compose -f test/integration/compose.yaml down
```

The Compose file publishes `mongo:8.0` on `127.0.0.1:27018` with its data on a tmpfs.

## Local mongod

Requires MongoDB 8.0 (`brew install mongodb-community@8.0`) or any `mongod` on `PATH`.

```sh
make mongo-up
make test-integration
make mongo-down
```

`make mongo-up` starts `mongod --replSet ucs-test --bind_ip localhost --port 27018 --setParameter enableTestCommands=1` with `bin/mongo/data` as its data directory, and refuses when the port is already in use. It does not initialize the replica set; the first test run does.

## CI service container

Start MongoDB as a service, export both variables and run `make test-integration`. No initialization step is needed.

```yaml
services:
  mongo:
    image: mongo:8.0
    command: ["mongod", "--replSet", "ucs-test", "--bind_ip_all", "--port", "27018", "--setParameter", "enableTestCommands=1"]
    ports: ["127.0.0.1:27018:27018"]
```

## Running

`make test-integration` runs the full suite with both variables set. `UCS_TEST_MONGO_URI` defaults to `mongodb://127.0.0.1:27018/?replicaSet=ucs-test`; override it with `MONGO_URI`, or disable the fail-point scenarios with `FAILPOINTS=0`.

The target runs one package at a time (`-p 1`). MongoDB keeps a single server-wide `failCommand` fail point and three packages configure it. In a parallel `go test ./...`, one package can replace the setting of another and fail it intermittently; run with `-p 1` when both variables are set.

## Layout

| Path                                                 | Contents                                                    |
| ---------------------------------------------------- | ----------------------------------------------------------- |
| [integration/compose.yaml](integration/compose.yaml) | The Docker Compose fixture                                  |
| [mongoshutdown](mongoshutdown/main.go)               | Sends `shutdownServer` for `make mongo-down`; needs only Go |

## Makefile variables

| Variable        | Default                                          | Purpose                                 |
| --------------- | ------------------------------------------------ | --------------------------------------- |
| `MONGO_PORT`    | `27018`                                          | Port of the local replica set           |
| `MONGO_DBPATH`  | `bin/mongo/data`                                 | Data directory of the local replica set |
| `MONGO_LOG`     | `bin/mongo/mongod.log`                           | Log file of the local replica set       |
| `MONGO_PIDFILE` | `bin/mongo/mongod.pid`                           | PID file of the local replica set       |
| `MONGO_URI`     | `mongodb://127.0.0.1:27018/?replicaSet=ucs-test` | Value of `UCS_TEST_MONGO_URI`           |
| `FAILPOINTS`    | `1`                                              | Value of `UCS_TEST_MONGO_FAILPOINTS`    |
