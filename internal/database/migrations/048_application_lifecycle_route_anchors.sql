-- Preserve the 039 insert guards and all existing immutable pins. Only the
-- nested route record gains a second shape. A V2 upgrade has a journal and
-- may have generation zero. A V2 rebind has a positive generation and receipt.
DROP TRIGGER application_lifecycle_operation_valid_insert;

CREATE TRIGGER application_lifecycle_operation_valid_insert
BEFORE INSERT ON application_lifecycle_operations
WHEN EXISTS (
        SELECT 1 FROM application_lifecycle_operations o
        WHERE o.job_id=NEW.job_id
           OR (o.app_id=NEW.app_id AND o.desired_revision=NEW.desired_revision)
           OR (o.app_id=NEW.app_id AND o.action=NEW.action AND o.idempotency_key=NEW.idempotency_key)
    )
    OR NOT EXISTS (
        SELECT 1
        FROM jobs j
        JOIN application_desired_lifecycle_transitions t
          ON t.job_id=j.id AND t.action=j.type
        JOIN application_desired_lifecycle_heads h
          ON h.app_id=t.app_id AND h.revision_number=t.revision_number
        JOIN deployments d
          ON d.id=NEW.deployment_id AND d.app_id=t.app_id
        JOIN generated_runtime_deployments rd
          ON rd.deployment_id=d.id AND rd.app_id=d.app_id
        JOIN generated_runtime_active_heads ah
          ON ah.app_id=d.app_id AND ah.deployment_id=d.id
        JOIN deployment_plan_revisions p
          ON p.id=d.deployment_plan_revision_id AND p.app_id=d.app_id
             AND p.revision_number=d.deployment_plan_revision_number
        WHERE j.id=NEW.job_id AND j.type=NEW.action
          AND j.resource_type='application' AND j.resource_id=NEW.app_id
          AND j.requested_by=NEW.actor_id AND j.idempotency_key=NEW.idempotency_key
          AND j.input_json='{}'
          AND t.app_id=NEW.app_id AND t.revision_number=NEW.desired_revision
          AND t.expected_revision=NEW.expected_revision AND t.actor_id=NEW.actor_id
          AND d.status='succeeded' AND d.provenance_initialized=1
          AND d.runtime_strategy='generated_node'
          AND d.release_id=NEW.release_id
          AND d.deployment_plan_revision_id=NEW.plan_revision_id
          AND d.deployment_plan_revision_number=NEW.plan_revision_number
          AND COALESCE(d.actual_configuration_revision_id,'')=NEW.configuration_revision_id
          AND d.actual_configuration_revision_number=NEW.configuration_revision_number
          AND rd.release_id=NEW.release_id AND rd.phase='succeeded'
          AND rd.candidate_slot=NEW.slot
          AND ah.release_id=NEW.release_id AND ah.slot=NEW.slot
          AND ah.generation=NEW.active_generation
          AND p.strategy='generated_node' AND p.component_count IN (1,2)
          AND p.component_count=(SELECT COUNT(*) FROM application_lifecycle_operation_components c WHERE c.job_id=NEW.job_id)
          AND p.component_count=(SELECT COUNT(*) FROM generated_runtime_components rc WHERE rc.deployment_id=NEW.deployment_id)
          AND (
             (NEW.configuration_revision_number=0 AND NEW.configuration_revision_id='' AND NEW.configuration_format=0)
             OR EXISTS (
                SELECT 1 FROM application_configuration_revisions cr
                WHERE cr.id=NEW.configuration_revision_id AND cr.app_id=NEW.app_id
                  AND cr.revision_number=NEW.configuration_revision_number
                  AND cr.bundle_version=NEW.configuration_format
             )
          )
    )
    OR json_type(NEW.pins_json)<>'object'
    OR (SELECT COUNT(*) FROM json_each(NEW.pins_json))<>10
    OR (SELECT COUNT(DISTINCT key) FROM json_each(NEW.pins_json))<>10
    OR EXISTS (SELECT 1 FROM json_each(NEW.pins_json) WHERE key NOT IN (
        'version','deploymentId','releaseId','slot','activeGeneration','planRevision',
        'configuration','baselineDisposition','components','route'))
    OR json_type(NEW.pins_json,'$.version')<>'integer'
    OR json_type(NEW.pins_json,'$.deploymentId')<>'text'
    OR json_type(NEW.pins_json,'$.releaseId')<>'text'
    OR json_type(NEW.pins_json,'$.slot')<>'text'
    OR json_type(NEW.pins_json,'$.activeGeneration')<>'integer'
    OR json_type(NEW.pins_json,'$.baselineDisposition')<>'text'
    OR json_extract(NEW.pins_json,'$.version')<>1
    OR json_extract(NEW.pins_json,'$.deploymentId')<>NEW.deployment_id
    OR json_extract(NEW.pins_json,'$.releaseId')<>NEW.release_id
    OR json_extract(NEW.pins_json,'$.slot')<>NEW.slot
    OR json_extract(NEW.pins_json,'$.activeGeneration')<>NEW.active_generation
    OR json_extract(NEW.pins_json,'$.baselineDisposition')<>NEW.baseline_disposition
    OR json_type(NEW.pins_json,'$.planRevision')<>'object'
    OR (SELECT COUNT(*) FROM json_each(json_extract(NEW.pins_json,'$.planRevision')))<>2
    OR (SELECT COUNT(DISTINCT key) FROM json_each(json_extract(NEW.pins_json,'$.planRevision')))<>2
    OR EXISTS (SELECT 1 FROM json_each(json_extract(NEW.pins_json,'$.planRevision')) WHERE key NOT IN ('id','number'))
    OR json_type(NEW.pins_json,'$.planRevision.id')<>'text'
    OR json_type(NEW.pins_json,'$.planRevision.number')<>'integer'
    OR json_extract(NEW.pins_json,'$.planRevision.id')<>NEW.plan_revision_id
    OR json_extract(NEW.pins_json,'$.planRevision.number')<>NEW.plan_revision_number
    OR json_type(NEW.pins_json,'$.configuration')<>'object'
    OR (SELECT COUNT(*) FROM json_each(json_extract(NEW.pins_json,'$.configuration')))<>5
    OR (SELECT COUNT(DISTINCT key) FROM json_each(json_extract(NEW.pins_json,'$.configuration')))<>5
    OR EXISTS (SELECT 1 FROM json_each(json_extract(NEW.pins_json,'$.configuration')) WHERE key NOT IN (
        'revisionId','revisionNumber','formatVersion','planRevision','runtimeComponents'))
    OR json_type(NEW.pins_json,'$.configuration.revisionId')<>'text'
    OR json_type(NEW.pins_json,'$.configuration.revisionNumber')<>'integer'
    OR json_type(NEW.pins_json,'$.configuration.formatVersion')<>'integer'
    OR json_extract(NEW.pins_json,'$.configuration.revisionId')<>NEW.configuration_revision_id
    OR json_extract(NEW.pins_json,'$.configuration.revisionNumber')<>NEW.configuration_revision_number
    OR json_extract(NEW.pins_json,'$.configuration.formatVersion')<>NEW.configuration_format
    OR json_extract(NEW.pins_json,'$.configuration.planRevision.id')<>NEW.plan_revision_id
    OR json_extract(NEW.pins_json,'$.configuration.planRevision.number')<>NEW.plan_revision_number
    OR json_type(NEW.pins_json,'$.configuration.planRevision')<>'object'
    OR (SELECT COUNT(*) FROM json_each(json_extract(NEW.pins_json,'$.configuration.planRevision')))<>2
    OR (SELECT COUNT(DISTINCT key) FROM json_each(json_extract(NEW.pins_json,'$.configuration.planRevision')))<>2
    OR EXISTS (SELECT 1 FROM json_each(json_extract(NEW.pins_json,'$.configuration.planRevision')) WHERE key NOT IN ('id','number'))
    OR json_type(NEW.pins_json,'$.configuration.planRevision.id')<>'text'
    OR json_type(NEW.pins_json,'$.configuration.planRevision.number')<>'integer'
    OR json_type(NEW.pins_json,'$.configuration.runtimeComponents')<>'array'
    OR json_array_length(NEW.pins_json,'$.configuration.runtimeComponents')<>
       (SELECT COUNT(*) FROM application_lifecycle_operation_components c WHERE c.job_id=NEW.job_id)
    OR json_type(NEW.pins_json,'$.components')<>'array'
    OR json_array_length(NEW.pins_json,'$.components')<>
       (SELECT COUNT(*) FROM application_lifecycle_operation_components c WHERE c.job_id=NEW.job_id)
    OR EXISTS (
        SELECT 1 FROM json_each(NEW.pins_json,'$.components') jc
        WHERE json_type(jc.value)<>'object'
           OR (SELECT COUNT(*) FROM json_each(jc.value))<>14
           OR (SELECT COUNT(DISTINCT key) FROM json_each(jc.value))<>14
           OR EXISTS (SELECT 1 FROM json_each(jc.value) WHERE key NOT IN (
              'name','role','technology','containerId','containerName','artifactId','imageContentId',
              'buildDefinitionDigest','networkName','networkAlias','internalPort','workingDirectory',
              'runCommandDigest','limits'))
           OR json_type(jc.value,'$.name')<>'text'
           OR json_type(jc.value,'$.role')<>'text'
           OR json_type(jc.value,'$.technology')<>'text'
           OR json_type(jc.value,'$.containerId')<>'text'
           OR json_type(jc.value,'$.containerName')<>'text'
           OR json_type(jc.value,'$.artifactId')<>'text'
           OR json_type(jc.value,'$.imageContentId')<>'text'
           OR json_type(jc.value,'$.buildDefinitionDigest')<>'text'
           OR json_type(jc.value,'$.networkName')<>'text'
           OR json_type(jc.value,'$.networkAlias')<>'text'
           OR json_type(jc.value,'$.internalPort')<>'integer'
           OR json_type(jc.value,'$.workingDirectory')<>'text'
           OR json_type(jc.value,'$.runCommandDigest')<>'text'
           OR length(json_extract(jc.value,'$.name')) NOT BETWEEN 1 AND 256
           OR length(json_extract(jc.value,'$.role')) NOT BETWEEN 1 AND 64
           OR length(json_extract(jc.value,'$.technology')) NOT BETWEEN 1 AND 64
           OR length(json_extract(jc.value,'$.networkName')) NOT BETWEEN 1 AND 128
           OR length(json_extract(jc.value,'$.networkAlias')) NOT BETWEEN 1 AND 128
           OR json_extract(jc.value,'$.internalPort') NOT BETWEEN 1 AND 65535
           OR length(json_extract(jc.value,'$.workingDirectory'))>1024
           OR length(json_extract(jc.value,'$.runCommandDigest'))<>64
           OR json_extract(jc.value,'$.runCommandDigest') GLOB '*[^0-9a-f]*'
           OR NOT EXISTS (
              SELECT 1
              FROM application_lifecycle_operation_components oc
              JOIN generated_runtime_components rc
                ON rc.deployment_id=NEW.deployment_id AND rc.component_name=oc.component_name
              JOIN generated_image_artifacts a ON a.id=rc.image_artifact_id
              WHERE oc.job_id=NEW.job_id AND oc.ordinal=CAST(jc.key AS INTEGER)
                AND oc.component_name=json_extract(jc.value,'$.name')
                AND rc.slot=NEW.slot AND rc.container_id=json_extract(jc.value,'$.containerId')
                AND rc.container_name=json_extract(jc.value,'$.containerName')
                AND rc.image_artifact_id=json_extract(jc.value,'$.artifactId')
                AND a.image_content_id=json_extract(jc.value,'$.imageContentId')
                AND a.build_definition_digest=json_extract(jc.value,'$.buildDefinitionDigest')
                AND a.release_id=NEW.release_id AND a.component_id=oc.component_name
                AND a.state='ready'
           )
           OR json_type(jc.value,'$.limits')<>'object'
           OR (SELECT COUNT(*) FROM json_each(json_extract(jc.value,'$.limits')))<>10
           OR (SELECT COUNT(DISTINCT key) FROM json_each(json_extract(jc.value,'$.limits')))<>10
           OR EXISTS (SELECT 1 FROM json_each(json_extract(jc.value,'$.limits')) WHERE key NOT IN (
              'memoryBytes','memorySwapBytes','cpuQuota','cpuPeriod','pidsLimit','tmpfsBytes',
              'logDriver','logMaxSize','logMaxFiles','hardeningPolicyVersion'))
           OR json_type(jc.value,'$.limits.memoryBytes')<>'integer'
           OR json_type(jc.value,'$.limits.memorySwapBytes')<>'integer'
           OR json_type(jc.value,'$.limits.cpuQuota')<>'integer'
           OR json_type(jc.value,'$.limits.cpuPeriod')<>'integer'
           OR json_type(jc.value,'$.limits.pidsLimit')<>'integer'
           OR json_type(jc.value,'$.limits.tmpfsBytes')<>'integer'
           OR json_type(jc.value,'$.limits.logDriver')<>'text'
           OR json_type(jc.value,'$.limits.logMaxSize')<>'text'
           OR json_type(jc.value,'$.limits.logMaxFiles')<>'integer'
           OR json_type(jc.value,'$.limits.hardeningPolicyVersion')<>'text'
           OR json_extract(jc.value,'$.limits.memoryBytes')<1
           OR json_extract(jc.value,'$.limits.memorySwapBytes')<json_extract(jc.value,'$.limits.memoryBytes')
           OR json_extract(jc.value,'$.limits.cpuQuota')<1
           OR json_extract(jc.value,'$.limits.cpuPeriod')<1
           OR json_extract(jc.value,'$.limits.pidsLimit')<1
           OR json_extract(jc.value,'$.limits.tmpfsBytes')<0
           OR length(json_extract(jc.value,'$.limits.logDriver')) NOT BETWEEN 1 AND 64
           OR length(json_extract(jc.value,'$.limits.logMaxSize')) NOT BETWEEN 1 AND 64
           OR json_extract(jc.value,'$.limits.logMaxFiles')<1
           OR length(json_extract(jc.value,'$.limits.hardeningPolicyVersion')) NOT BETWEEN 1 AND 128
    )
    OR EXISTS (
        SELECT 1 FROM application_lifecycle_operation_components oc
        WHERE oc.job_id=NEW.job_id AND (
          json_extract(NEW.pins_json,'$.configuration.runtimeComponents['||oc.ordinal||']') IS NOT oc.component_name
          OR json_extract(NEW.pins_json,'$.components['||oc.ordinal||'].name') IS NOT oc.component_name
        )
    )
    OR EXISTS (
        SELECT 1 FROM application_lifecycle_operation_components first
        JOIN application_lifecycle_operation_components second
          ON second.job_id=first.job_id AND second.ordinal>first.ordinal
        WHERE first.job_id=NEW.job_id AND first.component_name>=second.component_name
    )
    OR CASE WHEN json_type(NEW.pins_json,'$.route.version') IS NULL THEN
        (json_type(NEW.pins_json,'$.route')<>'object'
            OR (SELECT COUNT(*) FROM json_each(json_extract(NEW.pins_json,'$.route')))<>6
            OR (SELECT COUNT(DISTINCT key) FROM json_each(json_extract(NEW.pins_json,'$.route')))<>6
            OR EXISTS (SELECT 1 FROM json_each(json_extract(NEW.pins_json,'$.route')) WHERE key NOT IN (
               'selectedLineageKind','selectedLineageGeneration','selectedLineageOperationId',
               'selectedLineageTerminalDigest','protectedFormatVersion','targetRecordDigest'))
            OR json_type(NEW.pins_json,'$.route.selectedLineageKind')<>'text'
            OR json_type(NEW.pins_json,'$.route.selectedLineageGeneration')<>'integer'
            OR json_type(NEW.pins_json,'$.route.selectedLineageOperationId')<>'text'
            OR json_type(NEW.pins_json,'$.route.selectedLineageTerminalDigest')<>'text'
            OR json_type(NEW.pins_json,'$.route.protectedFormatVersion')<>'integer'
            OR json_type(NEW.pins_json,'$.route.targetRecordDigest')<>'text'
            OR json_extract(NEW.pins_json,'$.route.selectedLineageKind') NOT IN ('gateway_upgrade','gateway_rebind')
            OR json_extract(NEW.pins_json,'$.route.selectedLineageGeneration')<1
            OR length(json_extract(NEW.pins_json,'$.route.selectedLineageOperationId'))<1
            OR length(json_extract(NEW.pins_json,'$.route.selectedLineageTerminalDigest'))<>64
            OR json_extract(NEW.pins_json,'$.route.selectedLineageTerminalDigest') GLOB '*[^0-9a-f]*'
            OR json_extract(NEW.pins_json,'$.route.protectedFormatVersion')<1
            OR length(json_extract(NEW.pins_json,'$.route.targetRecordDigest'))<>64
            OR json_extract(NEW.pins_json,'$.route.targetRecordDigest') GLOB '*[^0-9a-f]*')
    ELSE
        json_type(NEW.pins_json,'$.route') IS NOT 'object'
        OR (SELECT COUNT(*) FROM json_each(NEW.pins_json,'$.route'))<>8
        OR (SELECT COUNT(DISTINCT key) FROM json_each(NEW.pins_json,'$.route'))<>8
        OR json_type(NEW.pins_json,'$.route.version') IS NOT 'integer'
        OR json_extract(NEW.pins_json,'$.route.version') IS NOT 2
        OR json_type(NEW.pins_json,'$.route.protectedFormatVersion') IS NOT 'integer'
        OR json_extract(NEW.pins_json,'$.route.protectedFormatVersion') IS NOT 2
        OR json_type(NEW.pins_json,'$.route.selectedLineageGeneration') IS NOT 'integer'
        OR typeof(json_extract(NEW.pins_json,'$.route.selectedLineageGeneration'))<>'integer'
        OR json_type(NEW.pins_json,'$.route.selectedLineageOperationId') IS NOT 'text'
        OR length(json_extract(NEW.pins_json,'$.route.selectedLineageOperationId'))<>36
        OR json_extract(NEW.pins_json,'$.route.selectedLineageOperationId') NOT GLOB '????????-????-????-????-????????????'
        OR length(replace(json_extract(NEW.pins_json,'$.route.selectedLineageOperationId'),'-',''))<>32
        OR replace(json_extract(NEW.pins_json,'$.route.selectedLineageOperationId'),'-','') GLOB '*[^0-9a-f]*'
        OR json_type(NEW.pins_json,'$.route.originDigest') IS NOT 'text'
        OR json_type(NEW.pins_json,'$.route.targetRecordDigest') IS NOT 'text'
        OR EXISTS (
            SELECT 1 FROM json_each(NEW.pins_json,'$.route')
            WHERE type='text' AND (
                instr(value,char(0))<>0 OR
                (key IN ('originDigest','targetRecordDigest','selectedLineageJournalDigest','selectedLineageTerminalDigest')
                    AND (length(value)<>64 OR value GLOB '*[^0-9a-f]*'))
            )
        )
        OR CASE json_extract(NEW.pins_json,'$.route.selectedLineageKind')
            WHEN 'gateway_upgrade' THEN
                json_extract(NEW.pins_json,'$.route.selectedLineageGeneration')<0
                OR json_type(NEW.pins_json,'$.route.selectedLineageJournalDigest') IS NOT 'text'
                OR json_type(NEW.pins_json,'$.route.selectedLineageTerminalDigest') IS NOT NULL
            WHEN 'gateway_rebind' THEN
                json_extract(NEW.pins_json,'$.route.selectedLineageGeneration')<1
                OR json_type(NEW.pins_json,'$.route.selectedLineageTerminalDigest') IS NOT 'text'
                OR json_type(NEW.pins_json,'$.route.selectedLineageJournalDigest') IS NOT NULL
            ELSE 1
        END
    END
BEGIN SELECT RAISE(ABORT, 'invalid application lifecycle operation'); END;
