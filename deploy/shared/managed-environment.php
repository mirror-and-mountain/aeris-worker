<?php

$aerisEnvironmentType = getenv('AERIS_ENVIRONMENT_TYPE');
if (getenv('AERIS_MANAGED') !== 'true' || !in_array($aerisEnvironmentType, ['dev', 'stage', 'production', 'demo'], true)) {
    throw new RuntimeException('Invalid Aeris managed environment configuration.');
}

define('AERIS_MANAGED', 'true');
define('AERIS_ENVIRONMENT_TYPE', $aerisEnvironmentType);
if ($aerisEnvironmentType === 'demo') {
    $aerisDemoLifetime = filter_var(getenv('AERIS_DEMO_LIFETIME_SECONDS'), FILTER_VALIDATE_INT, ['options' => ['min_range' => 1, 'max_range' => 9223372036]]);
    $aerisDemoStarted = getenv('AERIS_DEMO_STARTED_AT');
    $aerisDemoExpires = getenv('AERIS_DEMO_EXPIRES_AT');
    if ($aerisDemoLifetime === false) {
        throw new RuntimeException('Invalid Aeris demo lifetime configuration.');
    }
    if (($aerisDemoStarted === false || $aerisDemoStarted === '') && ($aerisDemoExpires === false || $aerisDemoExpires === '')) {
        $aerisDemoStarted = $aerisDemoExpires = null;
    } else {
        $aerisDemoStarted = filter_var($aerisDemoStarted, FILTER_VALIDATE_INT, ['options' => ['min_range' => 1]]);
        $aerisDemoExpires = filter_var($aerisDemoExpires, FILTER_VALIDATE_INT, ['options' => ['min_range' => 1]]);
        if ($aerisDemoStarted === false || $aerisDemoExpires === false || $aerisDemoExpires - $aerisDemoStarted !== $aerisDemoLifetime) {
            throw new RuntimeException('Invalid Aeris demo countdown configuration.');
        }
    }
    define('AERIS_DEMO_LIFETIME_SECONDS', $aerisDemoLifetime);
    define('AERIS_DEMO_STARTED_AT', $aerisDemoStarted);
    define('AERIS_DEMO_EXPIRES_AT', $aerisDemoExpires);
    unset($aerisDemoLifetime, $aerisDemoStarted, $aerisDemoExpires);
}
unset($aerisEnvironmentType);

if (is_file('/opt/aeris/app-prepend.php')) {
    require '/opt/aeris/app-prepend.php';
}
