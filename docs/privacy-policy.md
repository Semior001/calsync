# calsync privacy policy

calsync is a self-hosted service. Its operator runs it for a small, fixed
list of Google accounts. This policy covers every calsync instance that
links to it. The operator is the person who runs the instance and gave
your account access.

## What calsync stores

calsync keeps one SQLite database on the operator's server. It holds:

- the email address of your Google account;
- the OAuth refresh token Google issues when you sign in;
- for each feed you add: the ICS feed URL, the ID and name of the Google
  calendar it fills, and the sync state (last sync time, last error, cache
  validators and a hash of the last feed's events);
- for each feed: the filter rules you create (name and conditions, which
  can hold title text), the IDs and start times of the events you hide,
  and the titles, locations and descriptions you add to events.

calsync does not store the events themselves. It reads them from the feed
and writes them to your Google calendar on each sync. The filters page
keeps the parsed feed and the calendar time zone in server memory for 5
minutes.

"Export rules and details" on the filters page writes the rules and event
details of a feed to a file on your own device. The file holds no feed URL,
calendar or account data. calsync keeps no copy of it.

The browser keeps two cookies: a signed session cookie for up to 30 days,
and a short-lived cookie for the sign-in flow. calsync sets no tracking or
analytics cookies.

## How calsync uses Google data

calsync asks for three Google permissions:

- `openid` and `email`: to learn which account signed in and check it
  against the operator's list of allowed accounts.
- `https://www.googleapis.com/auth/calendar`: to list your calendars,
  create a calendar for a feed, and create, update and delete the events
  calsync copied from your feeds.

calsync only changes events it created itself. It marks each of them with a
private tag and leaves all other events alone.

calsync uses Google user data only to provide this sync. It does not sell
it, share it with third parties, use it for advertising, or use it to train
AI models. Its use of data from Google APIs follows the
[Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy),
including the Limited Use requirements.

## Where data goes

calsync talks only to Google (sign-in and the Calendar API) and to the ICS
feed URLs you add. The refresh token and the feed URLs are kept out of logs
and error messages.

## Deleting your data

- Deleting a feed in calsync deletes the events calsync copied for it and
  removes the feed, its rules, its hides and its event details from the
  database.
- To stop all access, revoke calsync at
  [myaccount.google.com/permissions](https://myaccount.google.com/permissions).
  The stored refresh token then stops working.
- To have your account record and refresh token deleted from the database,
  contact the operator.

## Contact

Contact the operator of your instance.
