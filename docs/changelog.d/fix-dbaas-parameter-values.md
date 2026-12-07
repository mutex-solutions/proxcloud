### Upgrade notes

- **Managed databases: `SET_PARAMETERS` refuses a request without `parameters` and reads numbers strictly** (#767,
  refs #721, `internal/platform/project/cloud_dbaas.go`, `internal/cloud/dbaas/parameters.go`). A request without the
  `parameters` key, or with `null` or a list, answers `400` where it answered `200` and cleared every setting; send
  `{"parameters": {}}` to clear them. A number in a string that is not a plain decimal (`NaN`, `Inf`, `1_0`, `1e3`,
  `+5`, `.5`, `010`, hex) answers `400`, and so do a fraction for an `int` or a `duration` (`200.5`, `"200.0"`) and a
  `bytes` size written that way (`NaNMB`, `1e1MB`, `010MB`). A JSON number is taken by its value (`1e3` as `1000`,
  `200.0` as `200`, `1e-400` as `0`). A database whose stored set holds such a value keeps running; the next change of
  its settings is refused until that value is written as a plain decimal. Nothing is to be done at the upgrade.

### Fixed

- **Managed databases: `SET_PARAMETERS` takes a number, refuses an absent set and checks numbers strictly** (#767, refs
  #721, `internal/platform/project/cloud_dbaas.go`, `internal/cloud/dbaas/parameters.go`,
  `internal/platform/mcp/tools_client.go`, `docs/managed-dbaas.md`). An `int`, `float` or `duration` setting also
  takes a JSON number (`{"random_page_cost": 1.1}` is stored as `"1.1"`); a `bytes`, `enum`, `bool` or `string`
  setting still takes a string only. A request without `parameters` was read as an empty set and cleared every
  setting; it is now refused. The value check read numbers with `strconv.ParseFloat`, which takes `NaN` (passes every
  bound), `1_0` (as 10), `1e-400` (as 0), exponents, hex and a leading zero (`010`, octal 8 to postgres), and it took a
  fraction for an `int`: a value an operator then refused or read as another number. A number in a string is now a
  plain decimal, `-` the only sign, and whole for an `int` or a `duration`; a JSON number is taken by its value. The
  `set_database_parameters` tool and the guide say so. *Test.* `TestValidateParametersNumbers`
  (`internal/cloud/dbaas/dbaas_test.go`, a table of values) and `TestDbaasSetParametersData`
  (`internal/platform/project/cloud_dbaas_test.go`); each fails without the change. Not verified on a lab.
