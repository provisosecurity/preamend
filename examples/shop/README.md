# Example: one shop, three environments

Two shared modules used by `stage`, `prod-eu` and `prod-us`, with old chart
versions on purpose. No cluster or cloud account needed; preamend only reads
the files and the public chart repositories.

```bash
preamend --dir examples/shop
preamend --dir examples/shop --first stage
preamend --dir examples/shop --show ingress-nginx
```
