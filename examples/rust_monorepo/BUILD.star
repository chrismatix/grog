# The cargo resolver reads the workspace manifests and synthesizes one
# :_cargo_package filegroup per crate, with the crate's path deps as edges.
dependency_resolver(
    name = "cargo",
    command = "builtin::cargo",
)

target(
    name = "workspace",
    inputs = [
        "Cargo.toml",
        "Cargo.lock",
    ],
)

# Cargo actions depend on the root manifest directly: a profile change
# leaves every deps.lock byte-identical, so the lockfile cutoff would hide it.
target(
    name = "manifest",
    inputs = ["Cargo.toml"],
)
