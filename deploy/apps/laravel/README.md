# Laravel app templates

Laravel-specific build stages, setup script and Compose overlays. The worker
combines these with `deploy/shared/` to build each Laravel site's environment.
See `deploy/README.md` for the app template contract.

- The site files are the Laravel project, mounted at `/var/www/html` with the
  web root at `/var/www/html/public`. SSH sessions and the browser editor open
  the project root.
- `laravel-setup.sh` stages the code from the `laravel/laravel` skeleton
  (`composer`), a Git repository (`git`) or the root environment's code
  (`site`), then runs `composer install`, writes `.env` with `APP_NAME` and a
  new `APP_KEY`, links storage, migrates the database and builds front-end
  assets when `package.json` exists and no Vite manifest is present.
- `public/storage` is a relative link (`../storage/app/public`) because
  backups refuse absolute symlinks. `laravel-storage-link.sh` runs from
  `/etc/entrypoint.d/` on every start and repairs a link that
  `php artisan storage:link` made absolute.
- Sites have no WordPress administrator, so creation takes no administrator
  details. Backups skip the WordPress table prefix; restores keep the
  destination `.env` with the source `APP_KEY` so encrypted data still
  decrypts.
- `APP_URL` follows address changes, which recreate the app container. A
  configuration cached with `php artisan config:cache` keeps the old URL until
  it is rebuilt.
- Platform settings come from the container environment, so they stay correct
  after clones, restores and address changes: `APP_ENV` (`local`, `staging` or
  `production`), `APP_DEBUG`, `APP_URL` and the `DB_*` connection. SSH
  sessions receive the same variables.
- The runtime image runs `php artisan queue:work` and `php artisan
  schedule:work` as S6 services (`laravel-s6/`) beside PHP-FPM and Apache.
- Development environments include a `test-db` MariaDB service with the empty
  database `laravel_tests` (user `root`, no password).
- New environments copy the root's code, skipping `vendor`, `node_modules`,
  `storage`, `bootstrap/cache`, `public/storage`, `public/hot`, `.git` and
  `.env*`, then run setup against a fresh database.
- Analytics is opt-in. When the portal enables it, production environments
  receive `AERIS_ANALYTICS_SCRIPT_URL` and `AERIS_ANALYTICS_WEBSITE_ID`
  (empty elsewhere). Add them to `config/services.php`:

  ```php
  'aeris_analytics' => [
      'script_url' => env('AERIS_ANALYTICS_SCRIPT_URL'),
      'website_id' => env('AERIS_ANALYTICS_WEBSITE_ID'),
  ],
  ```

  then add the tracker to the layout's `<head>`:

  ```blade
  @if (config('services.aeris_analytics.script_url') && config('services.aeris_analytics.website_id'))
      <script defer src="{{ config('services.aeris_analytics.script_url') }}" data-website-id="{{ config('services.aeris_analytics.website_id') }}"></script>
  @endif
  ```
