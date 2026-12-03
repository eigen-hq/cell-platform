# Managed Hosting Terms (draft)

These terms govern managed hosting of the platform for business customers: we run a dedicated cell for the customer and operate it. Self-hosting needs no contract with us; the AGPL alone covers it.

Draft status: not yet reviewed by a lawyer. Values in [brackets] are placeholders to fill before first use. Written for German law and business customers (B2B) only; the data processing agreement (DPA, [data-processing-agreement.md](data-processing-agreement.md)) is a separate document and part of every contract.

## 1 Scope and parties

1.1 [Legal name, address, register court and number] ("we") provides managed hosting to the business named in the order ("customer"). These terms apply to every order.

1.2 We contract only with businesses within the meaning of section 14 BGB, legal entities under public law and special funds under public law. We do not contract with consumers.

1.3 The customer's own general terms do not apply, even if we do not object to them or perform without reservation.

1.4 Order of precedence: the order, then the DPA for anything about personal data, then these terms, then the service description [link].

## 2 Service

2.1 We set up and run a cell for the customer: a dedicated cluster on servers reserved for this customer at our hosting provider [name, data center location in Germany]. No other customer's data or software runs in it.

2.2 Included:

- installing, updating, restarting, backing up and rolling back the platform and the apps the customer installs, through the platform's operator;
- the console, the API and the command-line tool, accounts and login, the cell's own mail server and the change log;
- AI agents that diagnose, repair and answer within the platform API (section 4);
- security updates of the platform and of the operating system of the cell's servers.

2.3 The order names the cell's size (servers, CPU, memory, storage). More capacity is available on request at the prices of the order.

2.4 The customer manages its cell through the console, the API and the command-line tool. It gets no shell or cluster access: every change runs through the platform, so it is checked, recorded and can be rolled back. Our staff access the servers only for operation and only as the DPA allows.

2.5 Not included unless the order says so: configuring and filling the apps, training, moving existing data into the cell, and building custom apps.

## 3 Apps and licenses

3.1 The customer chooses its apps. It installs them from our catalog or from a manifest it supplies, its own or a third party's.

3.2 Before we list an app in the catalog, we check that its license allows us to run it for customers. The app's license still binds the customer as its user. We do not warrant that an app suits the customer's purpose.

3.3 For apps from its own manifests, the customer makes sure it holds the rights to run them, including paid or enterprise licenses, and that the license allows a hosting provider to run them on its behalf. The customer holds us harmless from third-party claims over such apps, to the extent the customer is responsible for the infringement.

3.4 The platform itself is licensed under the GNU Affero General Public License version 3 (AGPL-3.0-only). These terms restrict none of the rights the AGPL grants. The customer can get the complete source of the version running in its cell at https://github.com/eigen-hq/eigen-platform and may run it itself at any time. The fees pay for operation and support, not for a license.

## 4 AI agents and model providers

4.1 The platform's agents diagnose faults, propose and carry out repairs, package apps and answer questions. They act only through the platform API, with the rights the customer gives them, and every action they take goes into the change log.

4.2 The agents use a language model through the cell's model gateway. The customer's admin chooses the model provider and enters the customer's own API key. The customer contracts with that provider directly and pays it; the provider is not our subcontractor. [Option, if we ever supply model access: provider, price and DPA in the order.]

4.3 What reaches the model provider: the task, the conversation and the results of the agents' calls, which can contain personal data. Secrets that people enter into forms do not reach it.

4.4 Changes that can be undone apply themselves after a snapshot and a health check, and roll back if the check fails. Changes that cannot be undone, such as deleting data, wait for a person's approval.

4.5 Model output can be wrong. The customer checks an agent's answer before relying on it and reads what it approves. This does not limit our liability under section 10.

4.6 As the deployer of these AI systems under the EU AI Act, the customer makes sure the people who use the agents know enough about them to do so (Art. 4 AI Act).

## 5 Availability, maintenance and support

5.1 The cell's console and API are available [99.5]% of each calendar month, measured at the cell's public address by our monitoring. Not counted as downtime: announced maintenance; faults the customer or its apps cause; services the customer chooses (model provider, its own backup target, its own domain); force majeure.

5.2 We run the apps and restore them when they fail, but an app's own availability depends on its software. The order may set a target for single apps.

5.3 We announce maintenance [5] working days ahead and do it within [Tuesday and Thursday, 22:00 to 02:00 CET]. Urgent security updates may happen at any time with as much notice as the risk allows.

5.4 Support through [channel], [Monday to Friday, 09:00 to 17:00 CET, except public holidays in [state]]. We respond within:

| Severity | Example | First response |
|---|---|---|
| Critical | The cell or its login is down | [2 hours] |
| High | One app is down, or backups fail | [4 hours] |
| Normal | A question, or a fault with a workaround | [1 working day] |

5.5 If availability falls below the target, the customer gets a credit of [x]% of that month's fee per started [0.5] points below it, at most [y]%. Credits count toward any damages under section 10.

## 6 Customer obligations and acceptable use

6.1 The customer keeps its access data secret, gives admin rights only to people who need them, and tells us without delay if it suspects misuse. The cell requires a second factor at login; the customer does not work around it.

6.2 The customer uses the cell only lawfully. In particular it does not store or publish unlawful content, infringe third-party rights, attack other systems, run open proxies or relays, or mine cryptocurrency.

6.3 The cell sends mail from addresses we provide. The customer sends mail only where it has consent or another legal basis, sends no unsolicited bulk mail, and keeps bounce and complaint rates [below 0.3%].

6.4 If the customer uses its own backup target (section 7.2), it keeps it reachable.

6.5 If the customer seriously breaches this section, or its cell endangers our infrastructure or third parties, we may block the affected part (one app, outgoing mail, or public access to the cell) as far as needed. We tell the customer without delay and lift the block once the cause is gone. Fees continue unless the block was unjustified.

## 7 Data, backups and confidentiality

7.1 The customer's data belong to the customer. We use them only to provide the service and as the DPA says: not to train AI models, not for our own analysis, never for sale.

7.2 The platform backs up the apps' databases and volumes on a schedule to a target outside the cell. Backups are encrypted in the cell before they leave it. The customer chooses the target and may change it at any time: backup storage supplied by us, named in the order, or its own (S3, SFTP, WebDAV or SMB).

7.3 Without a backup target, only snapshots inside the cell exist, and they do not survive the loss of its servers.

7.4 We process personal data on the customer's behalf under the DPA (Art. 28 GDPR).

7.5 The customer can export its data at any time: its backups at its own target, the action record and audit log from the console, and each app's data through the app.

7.6 Both parties keep confidential what they learn about the other's business through this contract, during the term and for [3] years after. This does not cover what is public, was already known, or must be disclosed by law.

## 8 Fees and payment

8.1 The fees are those of the order: a monthly fee per cell by its size, [a fee for backup storage we supply, by volume,] [and a setup fee]. All prices are net, plus statutory VAT.

8.2 We invoice [monthly in advance]. Invoices are due within [14] days without deduction.

8.3 The model provider bills the customer directly for model use (section 4.2).

8.4 If the customer pays late, statutory default interest and the lump sum under section 288 BGB apply. If it is more than [two monthly fees] in arrears, we may block the cell after a written warning with [14] days' notice.

8.5 We may change the fees at most once every [12] months, with [8] weeks' notice in text form, in line with our costs for servers, energy and staff. If an increase exceeds [5]%, the customer may terminate as of the day it takes effect.

8.6 The customer may set off only claims that are undisputed or established by a court.

## 9 Term, termination and exit

9.1 The contract starts when we hand over the cell. It runs for [one month] and renews by [one month] at a time unless either party terminates with [one month's] notice to the end of a term.

9.2 Either party may terminate for good cause without notice. For us, good cause includes payment arrears under section 8.4 and serious breaches of section 6 that continue after a warning.

9.3 Termination must be in text form (an email suffices).

9.4 Until the contract ends and for [30] days after, the customer can export its data and copy its backups. Because the platform is open source, the customer can also install it itself and restore its backups there; we help with the move on request at [hourly rate].

9.5 After that period we delete the cell, its volumes and all copies we hold within [30] days and confirm this in text form. Backups at the customer's own target stay under its control; backups on storage we supply are deleted with the cell. Statutory retention duties (such as for invoices) remain.

## 10 Defects and liability

10.1 The customer reports defects without delay, describing them as well as it can. We remedy them within a reasonable time. Liability without fault for defects that existed when the contract was made (section 536a (1), first case, BGB) is excluded.

10.2 We are liable without limit for intent and gross negligence, for injury to life, body or health, under a guarantee we gave, for defects we concealed fraudulently, and under the Product Liability Act.

10.3 For slight negligence we are liable only if we breach an essential obligation: one whose performance makes the contract possible at all and on which the customer may regularly rely. Liability is then limited to the damage that is typical for this kind of contract and was foreseeable when it was made.

10.4 For lost data, within sections 10.2 and 10.3, we are liable for the effort it takes to restore them from backups, as far as the data would have been restorable had a backup target been in use (section 7.2).

10.5 These limits also apply to the personal liability of our staff, representatives and agents.

## 11 Changes

11.1 We develop the platform continuously. We may change features for a valid reason (security, a change in law, technical progress, or replacing a building block with an equivalent one) if the change is reasonable for the customer and keeps the core service: the cell, the operation of its apps, backups and the availability under section 5.

11.2 We may change these terms only to follow a change in law or case law, to describe new services, or to close a gap that has become apparent. We announce a change in text form [6] weeks before it takes effect. The customer may then terminate as of that day. Changes to fees and to the scope of the service follow section 8.5 or need the customer's express agreement.

## 12 Final provisions

12.1 German law applies, excluding the UN Convention on Contracts for the International Sale of Goods.

12.2 If the customer is a merchant, a legal entity under public law or a special fund under public law, the exclusive venue is [city of our registered office]. We may also sue at the customer's seat.

12.3 Notices under this contract need text form unless these terms say otherwise.

12.4 The customer may assign rights under this contract only with our consent; section 354a HGB remains unaffected.

12.5 If a clause is invalid, the rest stays valid and the statutory provisions apply in its place.

12.6 [The German version is binding; this English version is for information.]
