# Data Processing Agreement (draft)

This agreement under Art. 28 GDPR governs how we ("processor") handle personal data in the customer's cell on behalf of the customer ("controller"). It is part of every managed hosting contract and applies alongside the Managed Hosting Terms ([managed-hosting-terms.md](managed-hosting-terms.md)).

Draft status: not yet reviewed by a lawyer. Values in [brackets] are placeholders. The model provider and a backup target of the customer's own are recipients the customer chooses and contracts with itself; they are not our sub-processors (section 5). Backup storage we supply is sub-processing (Annex 3).

## 1 Subject, duration, nature and purpose

1.1 Subject: running the customer's cell, the platform in it and the apps the customer installs, as the Managed Hosting Terms describe.

1.2 Nature: storing, hosting, backing up, restoring, transmitting and deleting data; operating apps; support; and the work of the platform's AI agents.

1.3 Purpose: providing the managed hosting service. We process the data for no other purpose.

1.4 Duration: as long as the hosting contract runs, and after it until the data are deleted under section 7.

1.5 Data subjects and data categories: Annex 1. The customer decides which data it brings into its cell.

## 2 Instructions

2.1 We process personal data only on the customer's documented instructions (Art. 28 (3) (a) GDPR), unless EU or member state law requires otherwise; we then tell the customer before processing, unless that law forbids it.

2.2 Documented instructions are: the hosting contract, this agreement, and what the customer's accounts set or start in the cell through the console, the API or the command-line tool. Actions the platform's agents take within the rights the customer gave them count as the customer's instructions.

2.3 Further instructions are given in text form. If we think an instruction breaks data protection law, we tell the customer without delay and may suspend it until the customer confirms or changes it.

## 3 Confidentiality and security

3.1 Only staff who need it for the service get access to personal data. They are bound to confidentiality in writing or by law, and the duty continues after their employment ends (Art. 28 (3) (b) GDPR).

3.2 We take the technical and organizational measures in Annex 2 (Art. 32 GDPR). We may adapt them to technical progress as long as the level of protection does not fall. We document material changes and tell the customer about them.

## 4 Sub-processors

4.1 The customer authorizes us in general to engage sub-processors (Art. 28 (2) GDPR). Those engaged when the contract is made are listed in Annex 3 and count as approved.

4.2 We announce a new or replaced sub-processor in text form at least [30] days before it starts. The customer may object within that time for an important data protection reason. If we cannot resolve the objection, either party may terminate the affected service as of the change.

4.3 We bind each sub-processor by contract to the same data protection duties as this agreement and remain liable to the customer for its work (Art. 28 (4) GDPR).

4.4 Services that only support our business and do not give access to the customer's data (such as telecommunications or cleaning) are not sub-processing.

## 5 Recipients the customer chooses

5.1 Some services in the cell send data to recipients that the customer's admin chooses and the customer contracts with itself (Annex 4). The main ones are the model provider the agents use and a backup target of the customer's own. We send data to them on the customer's instruction; they are not our sub-processors.

5.2 The customer is responsible for a lawful basis and its own data processing agreement with each such recipient, and for safeguards under Art. 44 ff. GDPR if the recipient processes data outside the EU or EEA.

5.3 The customer may instead use backup storage we supply. Its provider is then our sub-processor (Annex 3). The same holds if we ever supply model access; that provider is added to Annex 3 under section 4.

## 6 Support for the customer

6.1 Data subject rights: the customer answers requests itself through the console, the API and the apps, which let it find, export, correct and delete data. If a request reaches us, we forward it without delay and do not answer it ourselves. Where the customer cannot act alone, we help (Art. 28 (3) (e) GDPR).

6.2 Breaches: we notify the customer without undue delay, at most [24] hours after we become aware of a breach of the security of its personal data. The notice contains what Art. 33 (3) GDPR requires, as far as we know it, and we add what we learn later. We take measures to contain the breach and reduce its effects.

6.3 We support the customer, as far as our role allows, with its duties under Art. 32 to 36 GDPR: security, breach notifications, data protection impact assessments and prior consultation (Art. 28 (3) (f) GDPR).

6.4 We may charge support that goes beyond what this agreement or the law requires at [hourly rate], unless we caused the need for it.

## 7 Deletion and return

7.1 Until the contract ends and for [30] days after, the customer can export all its data and copy its backups (Managed Hosting Terms, section 9.4). This is the return under Art. 28 (3) (g) GDPR.

7.2 After that period we delete the cell, its volumes and every copy we hold within [30] days and confirm the deletion in text form, unless EU or member state law requires us to keep the data.

7.3 Backups at the customer's own target are under the customer's control and are not deleted by us. Backups on storage we supply are deleted under section 7.2.

7.4 During the contract, data the customer deletes in its cell leave the snapshots inside the cell within [retention period].

## 8 Evidence and audits

8.1 On request we give the customer the information it needs to show that we meet Art. 28 GDPR: this agreement's annexes, our hosting provider's certifications [e.g. ISO/IEC 27001], and the platform's source code, which is public.

8.2 The customer or an auditor it names, bound to confidentiality, may audit us on site [once a year] with [30] days' notice, during business hours and without disrupting operations. The customer bears its own costs; we may charge our effort at [hourly rate] unless the audit finds a material breach.

8.3 Audits of our sub-processors take place through their certifications and reports, as their contracts allow.

## 9 Location, liability, term and precedence

9.1 We process the data in data centers in Germany [locations]. We transfer data to a country outside the EU or EEA only on the customer's instruction (section 5) or with safeguards under Art. 44 ff. GDPR.

9.2 Liability toward data subjects follows Art. 82 GDPR. Between the parties, the liability rules of the Managed Hosting Terms apply.

9.3 This agreement runs as long as the hosting contract and ends once the data are deleted under section 7.

9.4 For anything about personal data, this agreement takes precedence over the Managed Hosting Terms. German law applies; the venue is that of the hosting contract.

## Annex 1: Data subjects and data categories

The customer decides what its apps hold; the rows below are what the platform itself processes plus typical app content.

| Data subjects | Data categories | Where |
|---|---|---|
| People with an account in the cell (staff, freelancers, guests) | Name, email address, groups and roles, login events, second-factor enrollment, IP addresses | Identity service, platform API, audit log |
| The same people, as users of the console and agents | Tasks, conversations with agents, approvals, action record | Platform API, change log |
| Correspondents | Mail content and metadata, mailbox contents | The cell's mail server |
| Anyone whose data the customer stores in its apps (customers, contacts, applicants, ...) | Documents, files, messages, calendars, contacts, code, and whatever else the apps hold | The apps and their databases and volumes, and their backups |

Special categories (Art. 9 GDPR) are processed only if the customer stores them in its apps; the measures in Annex 2 then apply to them as well.

## Annex 2: Technical and organizational measures

Rows without brackets describe what the platform does today; rows in brackets are still to be filled.

| Goal (Art. 32 GDPR) | Measure |
|---|---|
| Separation | One cell per customer on servers reserved for it; no other customer's data or software in it. |
| Encryption in transit | TLS on every public host (console, API, login, apps, mail on ports 465 and 993). Traffic between the cell's servers runs through WireGuard. |
| Encryption of backups | Databases, their write-ahead logs and volumes are encrypted in the cell before they leave it; backup targets are reached only over HTTPS or SFTP. |
| Encryption at rest | [Disk encryption of the servers: open] |
| Access control, people | Login requires a second factor and a minimum password length. Roles come from groups: admins, managers, auditors, and viewers who can only read. A security overview lists admins without a second factor and unused accounts; accounts can be locked and signed out. |
| Access control, agents | Agents act only through the platform API, with the rights they were given. Changes that cannot be undone wait for a person's approval. Secrets entered in forms are withheld from the model. |
| Change control | Nobody changes a cell by hand; every change runs through the platform: snapshot, change, health check, rollback on failure. The customer has no shell access. |
| Logging | An action record and audit log of who did what, exportable; a change log of every change. |
| Availability and recovery | Scheduled backups to a target outside the cell; restore into a fresh cell is tested. On cells with more than one server, volumes are replicated across them. |
| Software supply | Container images pinned to fixed versions; platform releases signed. [Cadence of security updates] |
| Our staff's access | [Who may reach the servers, how (keys with a second factor), how it is logged] |
| Physical security | [Hosting provider's data center measures and certification] |
| Organization | Staff bound to confidentiality. [Training, incident process, review of these measures once a year] |

## Annex 3: Sub-processors

| Sub-processor | Service | Location | Data |
|---|---|---|---|
| [Hosting provider, legal name and address] | Servers and network of the cell | [Data center locations, Germany] | Everything in the cell (Annex 1) |
| [Support tool, if any] | Support tickets | [Location] | What the customer writes in a ticket |
| [Backup storage provider, legal name and address] | Backup storage, only if the customer uses storage we supply | [Location, Germany] | Backups of the apps' databases and volumes, encrypted in the cell before they leave it |

## Annex 4: Recipients on the customer's instruction

Not sub-processors: the customer chooses them, contracts with them and needs its own data processing agreement with each (section 5).

| Recipient | Set by | What it receives |
|---|---|---|
| Model provider (e.g. Anthropic, or any OpenAI-compatible endpoint) | The customer's admin, with the customer's own API key | Agent tasks, conversations and the results of the agents' calls; never secrets entered in forms |
| Backup target of the customer's own (S3, SFTP, WebDAV or SMB) | The customer's admin | Encrypted backups of the apps' databases and volumes |
| External services an app connects to | The customer, by installing and configuring the app | What the app sends, as its own documentation describes |
