# Diagnostic environment names

This package names the opt-in diagnostic and harness environment variables,
reads them through `Value`, and holds the `Passthrough` list forwarded across
WSL boundaries. It deliberately does not parse values or apply diagnostic
policy; the package that implements each feature owns those rules.

Every diagnostic or harness switch a production package reads is named here
and read through `Value`, so treecheck's `RawEnvReadsDoNotGrow` can keep raw
environment reads from spreading. Keep `Passthrough` complete and return a
fresh slice so callers may modify it.
