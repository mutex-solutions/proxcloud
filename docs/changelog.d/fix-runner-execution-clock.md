### Fixed

- The runner console no longer reports the interval since assignment as verified execution time. The jobs API returns only lifecycle details and verified minutes, never the recorder's internal evidence. Runner charging remains off because the production App does not supply an independent execution clock.
