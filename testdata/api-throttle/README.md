# Recorded API cache evidence

`issue140.http` and `issue140-conditional.http` are the complete real GET and
conditional GET responses through the installed ghx gate on 2026-10-20. The
endpoint, host, UTC capture times and SHA-256 bindings are in PROVENANCE.json.
No token, request authorization or JIT data is retained. The second request used
the first response's ETag. Native gh exits 1 for the real HTTP 304; that exit is
recorded, not disguised as a successful command.

The tests replay the captured bytes, and calculate cooldown policy using their
unchanged headers. Retry counts/times are policy parameters, not observed rate
errors. No real 403/429/Retry-After response was retained by the installed gate;
that error-transport replay remains unobserved. No rate limit was provoked.

## Content-addressed Git read

`ghx-commit-a738f77.json` retains the commit and tree SHAs from a successful
GitHub REST GET of `/repos/chriscoveries/ghx/git/commits/a738f77e031ffd2fc26741d1d6ab86175f227376`
through ghx on December 3, 2026 UTC. The authenticated response reported
`Cache-Control: private, max-age=60, s-maxage=60`. The replay applies named
credential and cache-control policy controls to the projected body to exercise
lifetime and restart behavior. The retained
projection SHA-256 is `5cdc3f07c7eeb84e522512e11cfaf79482ed0dad2ff38f8ef8ae0cdbfcf704d8`.
