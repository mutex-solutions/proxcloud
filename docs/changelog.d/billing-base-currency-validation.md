### Fixed

- Creating or updating a billing configuration rejects missing currency codes and codes outside the platform's currency list. Before saving a change of base currency, the operator console warns that existing amounts are not converted and card collection fails for profiles left in another currency (#891).
