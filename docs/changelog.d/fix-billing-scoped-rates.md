### Upgrade notes

- The changes start with the next bill opened after the upgrade. Open and issued bills keep their calculation. Check discounts that used to include other locations: they may shrink. Set a zero rate on `existence` for a free flavor. Without a price, the next rate still covers missed time.

### Fixed

- Billing keeps surcharges and discounts within the plan's locations and no longer charges for free hours or minutes after a resize.
