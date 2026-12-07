<?php

$aerisEnvironmentType = getenv('AERIS_ENVIRONMENT_TYPE');
if (getenv('AERIS_MANAGED') !== 'true' || !in_array($aerisEnvironmentType, ['dev', 'stage', 'production', 'demo'], true)) {
    throw new RuntimeException('Invalid Aeris managed environment configuration.');
}

define('AERIS_MANAGED', 'true');
define('AERIS_ENVIRONMENT_TYPE', $aerisEnvironmentType);
unset($aerisEnvironmentType);
