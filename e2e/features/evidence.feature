Feature: Evidence
  Not for main: shows what the plugin does when the ObjectStore changes
  while it takes a backup.

  @objectstore-race
  Scenario: The ObjectStore changes while a backup runs
    Given a running cluster
    When a backup is taken
    And the ObjectStore is changed during the backup
    Then the backup is done
    And the backup is in the ObjectStore's status
