<?php

// Loaded by /opt/aeris/managed-environment.php before WordPress. Registering
// the hook in $wp_filter lets WordPress adopt it when plugin.php loads, so the
// tracker is emitted without a plugin or changes to the customer's theme.
$aerisAnalyticsScript = getenv('AERIS_ANALYTICS_SCRIPT_URL');
$aerisAnalyticsWebsite = getenv('AERIS_ANALYTICS_WEBSITE_ID');
if (
    AERIS_ENVIRONMENT_TYPE === 'production'
    && is_string($aerisAnalyticsScript)
    && is_string($aerisAnalyticsWebsite)
    && str_starts_with($aerisAnalyticsScript, 'https://')
    && filter_var($aerisAnalyticsScript, FILTER_VALIDATE_URL) !== false
    && preg_match('/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/', $aerisAnalyticsWebsite) === 1
) {
    $aerisAnalyticsTag = sprintf(
        '<script defer src="%s" data-website-id="%s"></script>' . "\n",
        htmlspecialchars($aerisAnalyticsScript, ENT_QUOTES),
        htmlspecialchars($aerisAnalyticsWebsite, ENT_QUOTES),
    );
    $GLOBALS['wp_filter']['wp_head'][10]['aeris_analytics'] = [
        'function' => static function () use ($aerisAnalyticsTag): void {
            echo $aerisAnalyticsTag;
        },
        'accepted_args' => 0,
    ];
    unset($aerisAnalyticsTag);
}
unset($aerisAnalyticsScript, $aerisAnalyticsWebsite);
