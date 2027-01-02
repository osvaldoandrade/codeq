//! Dependencies between the crates of the workspace point down the layers (ADR 0035).

#![allow(clippy::unwrap_used, clippy::panic)]

use std::collections::{BTreeMap, BTreeSet};
use std::process::Command;

use serde::Deserialize;

/// What a layer may use. A layer that is not among them may not be used by any other.
const RULES: &[(&str, &[&str])] = &[
    ("base", &["base"]),
    ("platform", &["base", "platform"]),
    ("rules", &["base", "rules"]),
    ("engine", &["base", "platform", "rules", "engine"]),
    ("application", &["base", "platform", "rules", "application"]),
    (
        "edge",
        &["base", "platform", "rules", "application", "edge"],
    ),
    (
        "binary",
        &[
            "base",
            "platform",
            "rules",
            "engine",
            "application",
            "edge",
            "binary",
        ],
    ),
    (
        "test",
        &["base", "platform", "rules", "engine", "application", "edge"],
    ),
];

#[derive(Deserialize)]
struct Metadata {
    packages: Vec<Package>,
}

#[derive(Deserialize)]
struct Package {
    name: String,
    metadata: Option<Extra>,
    dependencies: Vec<Dependency>,
}

#[derive(Deserialize)]
struct Extra {
    codeq: Option<Codeq>,
}

#[derive(Deserialize)]
struct Codeq {
    layer: String,
}

#[derive(Deserialize)]
struct Dependency {
    name: String,
    /// None for a normal dependency.
    kind: Option<String>,
}

/// Returns the crates of the workspace.
fn packages() -> Vec<Package> {
    let output = Command::new(env!("CARGO"))
        .args(["metadata", "--no-deps", "--offline", "--format-version=1"])
        .args([
            "--manifest-path",
            concat!(env!("CARGO_MANIFEST_DIR"), "/Cargo.toml"),
        ])
        .output()
        .unwrap();
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    serde_json::from_slice::<Metadata>(&output.stdout)
        .unwrap()
        .packages
}

fn layers(packages: &[Package]) -> BTreeMap<&str, &str> {
    let layer = |package: &Package| {
        let codeq = package
            .metadata
            .as_ref()
            .and_then(|extra| extra.codeq.as_ref());
        codeq.map(|codeq| codeq.layer.clone())
    };
    let mut known = BTreeMap::new();
    for package in packages {
        let layer = layer(package);
        let rule = RULES
            .iter()
            .find(|(name, _)| Some(*name) == layer.as_deref());
        let (name, _) = rule.unwrap_or_else(|| panic!("{} has the layer {layer:?}", package.name));
        known.insert(package.name.as_str(), *name);
    }
    known
}

#[test]
fn dependencies_point_down_the_layers() {
    let packages = packages();
    let layers = layers(&packages);
    assert!(layers.len() > 20, "only {} crates", layers.len());
    let mut wrong = Vec::new();
    for package in &packages {
        let layer = layers[package.name.as_str()];
        let (_, allowed) = RULES.iter().find(|(name, _)| *name == layer).unwrap();
        for used in &package.dependencies {
            let Some(other) = layers.get(used.name.as_str()) else {
                continue;
            };
            // A test may use whatever helps it.
            if used.kind.as_deref() != Some("dev") && !allowed.contains(other) {
                wrong.push(format!(
                    "{} ({layer}) uses {} ({other})",
                    package.name, used.name
                ));
            }
        }
    }
    assert!(wrong.is_empty(), "{wrong:#?}");
}

#[test]
fn the_command_line_contains_no_storage() {
    let packages = packages();
    let layers = layers(&packages);
    let uses: BTreeMap<_, _> = packages
        .iter()
        .map(|p| (p.name.as_str(), &p.dependencies))
        .collect();
    let (mut seen, mut next) = (BTreeSet::new(), vec!["codeq-cli"]);
    while let Some(name) = next.pop() {
        if seen.insert(name) {
            let used = uses.get(name).copied().into_iter().flatten();
            next.extend(
                used.filter(|d| d.kind.as_deref() != Some("dev"))
                    .map(|d| d.name.as_str()),
            );
        }
    }
    let storage: Vec<_> = seen
        .iter()
        .filter(|name| layers.get(*name) == Some(&"engine"))
        .collect();
    assert!(storage.is_empty(), "{storage:?}");
}
