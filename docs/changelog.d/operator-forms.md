### Fixed

- **Add flavor** no longer replaces a flavor that has the same slug. `POST /api/v1/admin/flavors` answers `409` for a slug in the catalog; a script that changes a flavor must use `PUT`.
- The operator console no longer says that nothing was changed when the answer to a change was lost. It says that there was no answer, and to look before you try again.
- A dialog of the operator console gives the keyboard focus back to the control that opened it. While flavors, operator roles, reverse DNS, physical servers, taxes, menu items, roles and the catalog are being saved, their dialog stays open, so a late answer cannot close the next one.
- A role is given to one person at a time. An entry with a space, a comma or a semicolon is refused, in the console and in the API: it fitted nobody, and both people went on with every permission. Look for such entries under System, Roles.
- The Flavors page says when the list could not be read, and shows its buttons only to operators who may use them. A wrong address block of a reverse zone is reported at the block, and a sandbox provider that cannot be saved names the field.
- On phones, long words in error messages, the metrics form, the release gates, the apps list and the switches of Reverse DNS fit the screen.
